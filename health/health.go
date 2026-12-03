// Package health runs dependency checks for readiness probes and serves the
// liveness and readiness endpoints.
//
// A check is a function, so any client with a ping fits without an adapter:
//
//	checks := health.New(5 * time.Second)
//	checks.Register("database", pool.Ping)
//	checks.Register("redis", func(ctx context.Context) error { return rdb.Ping(ctx).Err() })
package health

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultTimeout bounds a full round of checks when New is given zero.
const DefaultTimeout = 5 * time.Second

// Status values reported for each check and for the whole report. They are
// part of the /ready response contract.
const (
	StatusHealthy   = "healthy"
	StatusUnhealthy = "unhealthy"

	// StatusDegraded is a check that is failing and has not failed for the
	// grace of [WithGrace] yet. It does not make the report unhealthy.
	StatusDegraded = "degraded"
)

// CheckFunc reports a dependency as unhealthy by returning an error.
type CheckFunc func(ctx context.Context) error

// Result is the outcome of one check. Err is never serialized: a driver error
// can name hosts, users and databases, and /ready is public. A degraded
// result has its Err too.
type Result struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Err    error  `json:"-"`
}

// Report is the combined outcome of every check. Draining means the instance
// is shutting down: it is unhealthy on purpose, and no check ran.
type Report struct {
	Status   string   `json:"status"`
	Draining bool     `json:"draining,omitempty"`
	Checks   []Result `json:"checks,omitempty"`
}

type check struct {
	name string
	fn   CheckFunc
}

// Service holds the registered checks. Register them during initialization,
// before the first call to Check.
type Service struct {
	checks   []check
	timeout  time.Duration
	grace    time.Duration
	now      func() time.Time
	draining atomic.Bool

	mu sync.Mutex
	// failingSince is when each check that is failing was first seen to,
	// by its index. A check that passes is not in it.
	failingSince map[int]time.Time
	// passed holds the checks that have passed at least once.
	passed map[int]bool
}

// Option configures a Service.
type Option func(*Service)

// WithGrace makes readiness ride over a blip: a check that starts failing
// is reported as [StatusDegraded], and the instance stays ready, until it
// has failed at every probe for d. Then it is unhealthy. The first probe
// at which it passes makes it healthy again, with a new grace for its next
// failure.
//
// Without it one failed ping takes the instance out of the load balancer,
// and since every replica pings the same database, a blip of a second
// takes all of them out at once: the load balancer then has nowhere to
// send a request, for a database that is back before the next probe.
//
// Choose d to cover a few probe periods, and less than how long requests
// may fail before the instance is better out: 15 seconds with a probe
// every 5 is a start. The grace is counted between probes, so it means
// little when probes are further apart than d.
//
// What it does not do:
//   - It gives nothing to a check that has never passed: an instance that
//     starts with a dependency it cannot reach is unready from its first
//     probe, so a rollout does not count it in.
//   - It does not delay [Drain]: an instance that is shutting down is
//     unready at once.
//   - It comes on top of the prober's own threshold. A load balancer that
//     waits for three failed probes five seconds apart keeps the instance
//     for those fifteen seconds after the grace: one of the two is enough.
//   - It covers a check that fails. One that hangs makes the probe take the
//     timeout of [New], and a prober with a shorter one counts that as a
//     failure whatever the report would have said.
//   - It is not a filter for a dependency that flaps: each success starts
//     over, so a check that passes one probe in three is never unready.
func WithGrace(d time.Duration) Option {
	return func(s *Service) { s.grace = d }
}

// New creates a service whose rounds of checks are bounded by timeout, or by
// DefaultTimeout when timeout is zero.
func New(timeout time.Duration, opts ...Option) *Service {
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	s := &Service{timeout: timeout, now: time.Now, failingSince: make(map[int]time.Time), passed: make(map[int]bool)}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Register adds a named check. It panics on an empty name or a nil function,
// both of which are wiring mistakes caught at startup.
func (s *Service) Register(name string, fn CheckFunc) {
	if name == "" {
		panic("health: Register called with an empty name")
	}
	if fn == nil {
		panic("health: Register called with a nil check for " + name)
	}
	s.checks = append(s.checks, check{name: name, fn: fn})
}

// Drain takes the instance out of rotation before it shuts down: from now on
// Check reports it unhealthy, so /ready answers 503, and Drain waits delay
// (or until ctx is done) for the load balancer to notice and stop sending
// requests. Run it as the first shutdown hook, before the server closes its
// listener; without it, requests routed during that window are refused.
//
// The delay should cover a few readiness probe periods. It is spent before
// the shutdown budget, so the orchestrator's grace period has to cover both.
func (s *Service) Drain(ctx context.Context, delay time.Duration) error {
	s.draining.Store(true)
	if delay <= 0 {
		return nil
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return nil
}

// Check runs every registered check and reports the combined status.
//
// Checks run concurrently, so a probe over N dependencies costs the slowest
// one rather than the sum. The timeout bounds the whole round, and results
// keep registration order so the response is stable across calls.
func (s *Service) Check(ctx context.Context) Report {
	if s.draining.Load() {
		return Report{Status: StatusUnhealthy, Draining: true}
	}

	checkCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	results := make([]Result, len(s.checks))

	var wg sync.WaitGroup
	for i, c := range s.checks {
		wg.Go(func() {
			result := Result{Name: c.name, Status: StatusHealthy}
			if err := c.fn(checkCtx); err != nil {
				result.Status = StatusUnhealthy
				result.Err = err
			}

			// Each goroutine owns exactly one slot, so no lock is needed.
			results[i] = result
		})
	}
	wg.Wait()

	// A prober that hung up fails every check with its own cancellation:
	// that says nothing about the dependencies, and starts no clock.
	if ctx.Err() == nil {
		s.forgive(results)
	}

	status := StatusHealthy
	for _, result := range results {
		if result.Status == StatusUnhealthy {
			status = StatusUnhealthy
			break
		}
	}

	return Report{Status: status, Checks: results}
}

// forgive turns the failures that are younger than the grace into
// degraded results, and remembers since when each check has failed.
func (s *Service) forgive(results []Result) {
	if s.grace <= 0 {
		return
	}
	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range results {
		if results[i].Status == StatusHealthy {
			s.passed[i] = true
			delete(s.failingSince, i)
			continue
		}
		since, failing := s.failingSince[i]
		if !failing {
			since = now
			s.failingSince[i] = since
		}
		// Only what worked before is given time: a check that never passed
		// is a broken setup, not a blip.
		if s.passed[i] && now.Sub(since) < s.grace {
			results[i].Status = StatusDegraded
		}
	}
}
