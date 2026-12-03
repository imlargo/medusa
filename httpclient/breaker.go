package httpclient

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Breaker defaults, applied to a zero field.
const (
	DefaultBreakerFailures = 5
	DefaultBreakerCooldown = 30 * time.Second
)

// ErrBreakerOpen is the cause of the [ErrUnavailable] a call fails with
// while the client's breaker is open: the request was not sent.
//
//	if errors.Is(err, httpclient.ErrBreakerOpen) { ... }
var ErrBreakerOpen = errors.New("httpclient: the circuit breaker is open")

// BreakerState is what a breaker is doing with the calls it is given.
type BreakerState int

const (
	// BreakerClosed lets every call through. It is the state of a service
	// that answers.
	BreakerClosed BreakerState = iota

	// BreakerOpen fails every call at once, without sending it.
	BreakerOpen

	// BreakerHalfOpen lets one call through, the probe, and fails the
	// others until the probe has an answer. A probe that has none after
	// the client's timeout and a Cooldown is given up, and the next call
	// is the probe.
	BreakerHalfOpen
)

// String returns "closed", "open" or "half_open", for logs and metric
// labels.
func (s BreakerState) String() string {
	switch s {
	case BreakerClosed:
		return "closed"
	case BreakerOpen:
		return "open"
	case BreakerHalfOpen:
		return "half_open"
	}
	return fmt.Sprintf("BreakerState(%d)", int(s))
}

// Breaker configures [WithBreaker]. The zero value works.
type Breaker struct {
	// Failures is how many requests in a row have to fail for the breaker
	// to open, [DefaultBreakerFailures] when zero. Each attempt of a call
	// that is retried is one request.
	Failures int

	// Cooldown is how long the breaker stays open before it lets a probe
	// through, [DefaultBreakerCooldown] when zero.
	Cooldown time.Duration

	// OnStateChange is called after each change of state, for a log line
	// or a metric. Calls are made one at a time and in the order of the
	// changes, on the path of a request: it must not block, and it must
	// not use the client, which would wait for the call it is in.
	OnStateChange func(from, to BreakerState)
}

// WithBreaker stops the client from calling a service that is down. After
// Failures requests in a row have failed, the breaker opens: every call
// fails at once with [ErrUnavailable], caused by [ErrBreakerOpen], and
// nothing is sent. After Cooldown one request is let through. If it
// succeeds the breaker closes; if it fails, the breaker stays open for
// another Cooldown.
//
// Without it, each call to a service that is down waits for its timeout and
// retries, and holds a request or a worker for that long, while the retries
// add load to a service that is already failing.
//
// A request fails, for the breaker, when the failure is the other service's:
//
//   - it could not be reached;
//   - it did not answer in time, whether the client's timeout or the
//     deadline of the call's context ended the wait;
//   - it answered with a 5xx among the statuses of [WithRetryOn] (500, 502,
//     503 and 504 unless changed).
//
// A 2xx, and an answer outside [WithRetryOn] (a 404, a 422, a 501), show
// that the service is answering and count as a success. The rest count as
// neither, and leave the breaker as it was: a call its caller canceled or
// whose deadline had passed before it was sent, a 429 (the service is asking
// for fewer calls, and is not down), a redirect refused with an error
// ([WithCheckRedirect], or too many of them), and an address the SSRF guard
// refused.
//
// The answer is judged by its status line. A service that sends a 200 and
// then stalls the body does not open the breaker.
//
// A breaker belongs to one service: use it on a client with one base URL.
// On a client that calls many hosts, one of them being down would stop the
// calls to all.
//
// A call refused by an open breaker fails in microseconds, so retries that
// follow each other quickly are all refused. A job that calls through a
// breaker needs attempts that outlast Cooldown (more attempts, or a longer
// backoff), or it is given up while the service is coming back. Return
// [ErrBreakerOpen] as it is, never as a permanent failure: the same call
// works once the breaker closes.
//
// It panics on a negative Failures or Cooldown.
func WithBreaker(cfg Breaker) Option {
	if cfg.Failures < 0 || cfg.Cooldown < 0 {
		panic("httpclient: WithBreaker needs Failures and Cooldown that are not negative")
	}
	if cfg.Failures == 0 {
		cfg.Failures = DefaultBreakerFailures
	}
	if cfg.Cooldown == 0 {
		cfg.Cooldown = DefaultBreakerCooldown
	}
	return func(c *Client) { c.breaker = &breaker{cfg: cfg, now: time.Now, probeTTL: cfg.Cooldown} }
}

// outcome is how a request ended, as the breaker sees it.
type outcome int

const (
	// outcomeNone: the request says nothing about the service. Its caller
	// gave up, or it was never sent.
	outcomeNone outcome = iota
	outcomeSuccess
	outcomeFailure
)

// permit is what a request that may be sent carries back to the breaker
// with its outcome.
type permit struct {
	// probe is true for the one request a half-open breaker let through.
	probe bool

	// generation is the count of state changes when the request started. A
	// request that ends after the breaker changed state says nothing about
	// the state it is in now.
	generation uint64
}

// breaker is the state machine behind WithBreaker. A nil breaker lets
// everything through.
type breaker struct {
	cfg Breaker
	now func() time.Time

	mu         sync.Mutex
	state      BreakerState
	generation uint64
	failures   int
	openedAt   time.Time
	probing    bool
	probeAt    time.Time

	// probeTTL is how long a probe is waited for: the client's timeout,
	// which is how long its answer can take, and a cooldown more. Any less
	// and a service that answers slowly while it recovers would have each
	// probe given up before it answered, and the breaker would never
	// close.
	probeTTL time.Duration

	// hookMu orders the calls to OnStateChange. It is taken while mu is
	// still held and released after the call, so two changes reach the
	// hook in the order they happened.
	hookMu sync.Mutex
}

// allow reports whether a request may be sent now.
func (b *breaker) allow() (permit, bool) {
	if b == nil {
		return permit{}, true
	}

	b.mu.Lock()
	from := b.state
	p, allowed := b.allowLocked()
	b.unlockAndNotify(from)
	return p, allowed
}

func (b *breaker) allowLocked() (permit, bool) {
	switch b.state {
	case BreakerOpen:
		if b.now().Sub(b.openedAt) < b.cfg.Cooldown {
			return permit{}, false
		}
		b.setState(BreakerHalfOpen)
		return b.probe(), true
	case BreakerHalfOpen:
		if b.probing && b.now().Sub(b.probeAt) < b.probeTTL {
			return permit{}, false
		}
		// The last probe ended without an answer about the service, or is
		// lost: a request with no timeout that hangs must not keep the
		// breaker half-open forever. Its answer, if it ever comes, is no
		// longer this state's.
		b.generation++
		return b.probe(), true
	}
	return permit{generation: b.generation}, true
}

func (b *breaker) probe() permit {
	b.probing = true
	b.probeAt = b.now()
	return permit{probe: true, generation: b.generation}
}

// done records how the request p was given for ended, and reports whether
// the breaker is open after it.
func (b *breaker) done(p permit, result outcome) (open bool) {
	if b == nil {
		return false
	}

	b.mu.Lock()
	from := b.state
	b.doneLocked(p, result)
	open = b.state == BreakerOpen
	b.unlockAndNotify(from)
	return open
}

func (b *breaker) doneLocked(p permit, result outcome) {
	if p.generation != b.generation {
		return
	}

	if p.probe {
		b.probing = false
		switch result {
		case outcomeSuccess:
			b.failures = 0
			b.setState(BreakerClosed)
		case outcomeFailure:
			b.open()
		case outcomeNone:
			// Still half-open: the next request is the probe.
		}
		return
	}

	switch result {
	case outcomeSuccess:
		b.failures = 0
	case outcomeFailure:
		b.failures++
		if b.failures >= b.cfg.Failures {
			b.open()
		}
	case outcomeNone:
	}
}

func (b *breaker) open() {
	b.failures = 0
	b.openedAt = b.now()
	b.setState(BreakerOpen)
}

func (b *breaker) setState(state BreakerState) {
	b.state = state
	b.generation++
}

// unlockAndNotify releases mu, which the caller holds, and tells the hook
// when the state is no longer from.
func (b *breaker) unlockAndNotify(from BreakerState) {
	to := b.state
	if from == to || b.cfg.OnStateChange == nil {
		b.mu.Unlock()
		return
	}

	b.hookMu.Lock()
	b.mu.Unlock()
	defer b.hookMu.Unlock()
	b.cfg.OnStateChange(from, to)
}
