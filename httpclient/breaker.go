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
	// others until the probe has an answer.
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
	// or a metric. It may be called from several goroutines at once, and
	// it must not block: it runs on the path of a request.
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
// it could not be reached, it timed out, or it answered with one of the
// statuses of [WithRetryOn] (429, 500, 502, 503 and 504 unless changed).
// Any other answer, a 404 or a 422 included, shows that the service is
// answering and counts as a success. A call its own caller canceled counts
// as neither.
//
// A breaker belongs to one service: use it on a client with one base URL.
// On a client that calls many hosts, one of them being down would stop the
// calls to all.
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
	return func(c *Client) { c.breaker = &breaker{cfg: cfg, now: time.Now} }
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
}

// allow reports whether a request may be sent now.
func (b *breaker) allow() (permit, bool) {
	if b == nil {
		return permit{}, true
	}

	b.mu.Lock()
	from := b.state
	p, allowed := b.allowLocked()
	to := b.state
	b.mu.Unlock()

	b.changed(from, to)
	return p, allowed
}

func (b *breaker) allowLocked() (permit, bool) {
	switch b.state {
	case BreakerOpen:
		if b.now().Sub(b.openedAt) < b.cfg.Cooldown {
			return permit{}, false
		}
		b.setState(BreakerHalfOpen)
		b.probing = true
		return permit{probe: true, generation: b.generation}, true
	case BreakerHalfOpen:
		if b.probing {
			return permit{}, false
		}
		// The last probe ended without an answer about the service.
		b.probing = true
		return permit{probe: true, generation: b.generation}, true
	}
	return permit{generation: b.generation}, true
}

// done records how the request p was given for ended.
func (b *breaker) done(p permit, result outcome) {
	if b == nil {
		return
	}

	b.mu.Lock()
	from := b.state
	b.doneLocked(p, result)
	to := b.state
	b.mu.Unlock()

	b.changed(from, to)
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

// changed calls the hook, outside the lock so the hook may use the client.
func (b *breaker) changed(from, to BreakerState) {
	if from != to && b.cfg.OnStateChange != nil {
		b.cfg.OnStateChange(from, to)
	}
}
