package httpclient

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// clock is a time the test moves by hand.
type clock struct{ at time.Time }

func (c *clock) now() time.Time          { return c.at }
func (c *clock) advance(d time.Duration) { c.at = c.at.Add(d) }

type change struct{ from, to BreakerState }

func newTestBreaker(failures int, cooldown time.Duration) (*breaker, *clock, *[]change) {
	at := &clock{at: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	var changes []change
	b := &breaker{
		cfg: Breaker{
			Failures:      failures,
			Cooldown:      cooldown,
			OnStateChange: func(from, to BreakerState) { changes = append(changes, change{from, to}) },
		},
		now: at.now,
		// As on a client whose timeout is 30 seconds.
		probeTTL: cooldown + 30*time.Second,
	}
	return b, at, &changes
}

// send asks the breaker for a request and ends it with result. It reports
// whether the request was let through.
func send(b *breaker, result outcome) bool {
	p, allowed := b.allow()
	if allowed {
		b.done(p, result)
	}
	return allowed
}

func TestBreakerOpensAfterFailuresInARow(t *testing.T) {
	t.Parallel()
	b, _, changes := newTestBreaker(3, time.Minute)

	// A success between failures starts the count again.
	for _, result := range []outcome{outcomeFailure, outcomeFailure, outcomeSuccess, outcomeFailure, outcomeFailure} {
		if !send(b, result) {
			t.Fatal("the breaker refused a request before three failures in a row")
		}
	}
	// Neither a success nor a failure: the count stays where it was.
	if !send(b, outcomeNone) {
		t.Fatal("the breaker refused a request before three failures in a row")
	}
	if len(*changes) != 0 {
		t.Fatalf("the breaker changed state %v, want it still closed", *changes)
	}

	if !send(b, outcomeFailure) {
		t.Fatal("the breaker refused the request that was its third failure")
	}
	if send(b, outcomeSuccess) {
		t.Error("the breaker let a request through after three failures in a row")
	}
	if want := []change{{BreakerClosed, BreakerOpen}}; !slices.Equal(*changes, want) {
		t.Errorf("state changes = %v, want %v", *changes, want)
	}
}

func TestBreakerLetsOneProbeThroughAfterTheCooldown(t *testing.T) {
	t.Parallel()
	b, at, changes := newTestBreaker(1, time.Minute)
	send(b, outcomeFailure)

	at.advance(59 * time.Second)
	if send(b, outcomeSuccess) {
		t.Fatal("the breaker let a request through before its cooldown ended")
	}

	at.advance(time.Second)
	probe, allowed := b.allow()
	if !allowed {
		t.Fatal("the breaker refused the probe after its cooldown")
	}
	// While the probe has no answer, nothing else goes out.
	if _, allowed := b.allow(); allowed {
		t.Error("the breaker let a second request through while the probe was out")
	}

	b.done(probe, outcomeSuccess)
	for range 3 {
		if !send(b, outcomeSuccess) {
			t.Fatal("the breaker refused a request after the probe succeeded")
		}
	}
	want := []change{{BreakerClosed, BreakerOpen}, {BreakerOpen, BreakerHalfOpen}, {BreakerHalfOpen, BreakerClosed}}
	if !slices.Equal(*changes, want) {
		t.Errorf("state changes = %v, want %v", *changes, want)
	}
}

func TestBreakerStaysOpenWhenTheProbeFails(t *testing.T) {
	t.Parallel()
	b, at, changes := newTestBreaker(1, time.Minute)
	send(b, outcomeFailure)

	at.advance(time.Minute)
	if !send(b, outcomeFailure) {
		t.Fatal("the breaker refused the probe after its cooldown")
	}

	// Another whole cooldown, counted from the failed probe.
	at.advance(59 * time.Second)
	if send(b, outcomeSuccess) {
		t.Error("the breaker let a request through before the cooldown after a failed probe ended")
	}
	at.advance(time.Second)
	if !send(b, outcomeSuccess) {
		t.Error("the breaker refused the second probe")
	}

	want := []change{
		{BreakerClosed, BreakerOpen}, {BreakerOpen, BreakerHalfOpen}, {BreakerHalfOpen, BreakerOpen},
		{BreakerOpen, BreakerHalfOpen}, {BreakerHalfOpen, BreakerClosed},
	}
	if !slices.Equal(*changes, want) {
		t.Errorf("state changes = %v, want %v", *changes, want)
	}
}

// A probe whose caller gave up says nothing about the service. The breaker
// must not stay half-open forever waiting for it.
func TestBreakerProbesAgainWhenTheProbeHadNoAnswer(t *testing.T) {
	t.Parallel()
	b, at, _ := newTestBreaker(1, time.Minute)
	send(b, outcomeFailure)
	at.advance(time.Minute)

	if !send(b, outcomeNone) {
		t.Fatal("the breaker refused the probe after its cooldown")
	}
	second, allowed := b.allow()
	if !allowed {
		t.Fatal("the breaker refused a new probe after one that ended with no answer")
	}
	if _, allowed := b.allow(); allowed {
		t.Error("the breaker let two probes out at once")
	}
	b.done(second, outcomeSuccess)
	if !send(b, outcomeSuccess) {
		t.Error("the breaker refused a request after the second probe succeeded")
	}
}

// A request sent before the breaker opened ends after it: its answer is
// about the service as it was.
func TestBreakerIgnoresTheAnswerOfARequestFromAnEarlierState(t *testing.T) {
	t.Parallel()
	b, at, _ := newTestBreaker(1, time.Minute)

	slow, _ := b.allow()
	send(b, outcomeFailure) // opens it
	b.done(slow, outcomeSuccess)
	if send(b, outcomeSuccess) {
		t.Error("a late success closed an open breaker")
	}

	// The same from the other side: a late failure of a request sent while
	// closed does not fail the probe.
	at.advance(time.Minute)
	probe, allowed := b.allow()
	if !allowed {
		t.Fatal("the breaker refused the probe after its cooldown")
	}
	b.done(slow, outcomeFailure)
	b.done(probe, outcomeSuccess)
	if !send(b, outcomeSuccess) {
		t.Error("a late failure kept the breaker open after its probe succeeded")
	}
}

func TestANilBreakerLetsEverythingThrough(t *testing.T) {
	t.Parallel()
	var b *breaker
	for range 10 {
		if !send(b, outcomeFailure) {
			t.Fatal("a client without a breaker refused a request")
		}
	}
}

func TestBreakerStateNames(t *testing.T) {
	t.Parallel()
	names := map[BreakerState]string{
		BreakerClosed:    "closed",
		BreakerOpen:      "open",
		BreakerHalfOpen:  "half_open",
		BreakerState(42): "BreakerState(42)",
	}
	for state, want := range names {
		if got := state.String(); got != want {
			t.Errorf("String() = %q, want %q", got, want)
		}
	}
}

// A probe that never comes back is waited for as long as its answer can
// take, the client's timeout, and a cooldown more. Then the breaker stops
// waiting for it.
func TestBreakerStopsWaitingForAProbeThatNeverComesBack(t *testing.T) {
	t.Parallel()
	b, at, _ := newTestBreaker(1, time.Minute)
	send(b, outcomeFailure)
	at.advance(time.Minute)

	lost, allowed := b.allow()
	if !allowed {
		t.Fatal("the breaker refused the probe after its cooldown")
	}
	at.advance(89 * time.Second)
	if _, allowed := b.allow(); allowed {
		t.Fatal("the breaker sent a second probe while the first could still answer")
	}

	at.advance(time.Second)
	second, allowed := b.allow()
	if !allowed {
		t.Fatal("the breaker is still waiting for a probe that is lost")
	}
	// The lost probe's answer, when it comes, is not the second one's.
	b.done(lost, outcomeSuccess)
	if _, allowed := b.allow(); allowed {
		t.Error("the answer of the lost probe closed the breaker")
	}
	if open := b.done(second, outcomeFailure); !open {
		t.Error("done() = closed after the probe failed, want open")
	}
}

// A service that is coming back can answer slower than the cooldown. Its
// probe must still be the one that closes the breaker, or every probe would
// be given up before it answered.
func TestBreakerWaitsForAProbeSlowerThanTheCooldown(t *testing.T) {
	t.Parallel()
	b, at, _ := newTestBreaker(1, 5*time.Second)
	send(b, outcomeFailure)
	at.advance(5 * time.Second)

	probe, allowed := b.allow()
	if !allowed {
		t.Fatal("the breaker refused the probe after its cooldown")
	}
	at.advance(8 * time.Second)
	if _, allowed := b.allow(); allowed {
		t.Fatal("the breaker gave up a probe that can still answer")
	}
	b.done(probe, outcomeSuccess)
	if !send(b, outcomeSuccess) {
		t.Error("the breaker stayed open after its slow probe succeeded")
	}
}

// Many requests at once, for the race detector, and one thing to hold: the
// hook hears the changes in the order they happened, so each one starts
// where the last ended.
func TestBreakerTellsTheHookEachChangeInOrder(t *testing.T) {
	t.Parallel()
	var changes []change
	b := &breaker{
		cfg: Breaker{
			Failures: 2,
			Cooldown: time.Microsecond,
			// Appending needs no lock of its own: the calls are serial.
			OnStateChange: func(from, to BreakerState) { changes = append(changes, change{from, to}) },
		},
		now:      time.Now,
		probeTTL: time.Microsecond,
	}

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for i := range 2000 {
				p, allowed := b.allow()
				if !allowed {
					continue
				}
				b.done(p, outcome((worker+i)%3))
			}
		})
	}
	wg.Wait()

	if len(changes) == 0 {
		t.Fatal("the breaker never changed state")
	}
	state := BreakerClosed
	for i, c := range changes {
		if c.from != state {
			t.Fatalf("change %d is %s -> %s after the breaker was left %s", i, c.from, c.to, state)
		}
		state = c.to
	}
}
