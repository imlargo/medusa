package throttle_test

import (
	"sync"
	"testing"
	"time"

	"github.com/imlargo/medusa/postgres/pgtest"

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/throttle"
)

func TestDelayGrowsWithEachFailureUpToItsMaximum(t *testing.T) {
	t.Parallel()
	tests := []struct {
		failures int64
		want     time.Duration
	}{
		{0, 0},
		{throttle.FreeAttempts - 1, 0},
		{throttle.FreeAttempts, time.Second},
		{throttle.FreeAttempts + 1, 2 * time.Second},
		{throttle.FreeAttempts + 5, 32 * time.Second},
		{throttle.FreeAttempts + 9, 512 * time.Second},
		{throttle.FreeAttempts + 10, throttle.MaxDelay},
		{1 << 40, throttle.MaxDelay},
	}
	for _, tt := range tests {
		if got := throttle.Delay(tt.failures); got != tt.want {
			t.Errorf("Delay(%d) = %s, want %s", tt.failures, got, tt.want)
		}
	}
}

// clock is a time the test moves.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newThrottle(t *testing.T) (*throttle.Throttle, *clock) {
	t.Helper()
	at := &clock{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	return throttle.New(pgtest.New(t, migrations.FS), throttle.WithClock(at.Now)), at
}

func TestAnAccountWaitsLongerAfterEachFailure(t *testing.T) {
	t.Parallel()
	logins, at := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	attempt := func(want bool, when string) {
		t.Helper()
		if got, err := logins.Attempt(ctx, email); err != nil || got != want {
			t.Fatalf("Attempt() %s = %v, %v, want %v", when, got, err, want)
		}
	}

	for range throttle.FreeAttempts {
		attempt(true, "within the free attempts")
	}
	attempt(false, "right after the last free one")

	at.Advance(time.Second)
	attempt(true, "after the first wait")
	at.Advance(time.Second)
	attempt(false, "one second into a wait of two")
	// Asking during the wait did not make it longer.
	at.Advance(time.Second)
	attempt(true, "after the second wait")

	// Another account is not slowed by this one.
	if got, err := logins.Attempt(ctx, "grace@example.com"); err != nil || !got {
		t.Errorf("Attempt() of another account = %v, %v, want true", got, err)
	}

	// The wait has a ceiling: an account is never locked for longer.
	for range 20 {
		at.Advance(throttle.MaxDelay)
		attempt(true, "after the longest wait")
	}
	at.Advance(throttle.MaxDelay - time.Second)
	attempt(false, "just short of the longest wait")
}

func TestASuccessStartsTheCountOver(t *testing.T) {
	t.Parallel()
	logins, _ := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	for range throttle.FreeAttempts {
		if _, err := logins.Attempt(ctx, email); err != nil {
			t.Fatal(err)
		}
	}
	if err := logins.Succeeded(ctx, email); err != nil {
		t.Fatalf("Succeeded() = %v", err)
	}
	for range throttle.FreeAttempts {
		if got, err := logins.Attempt(ctx, email); err != nil || !got {
			t.Fatalf("Attempt() after a success = %v, %v, want the free attempts back", got, err)
		}
	}
}

func TestTheCountStartsOverAfterAQuietHour(t *testing.T) {
	t.Parallel()
	logins, at := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	for range throttle.FreeAttempts {
		if _, err := logins.Attempt(ctx, email); err != nil {
			t.Fatal(err)
		}
	}

	at.Advance(time.Hour + time.Second)
	if deleted, err := logins.DeleteStale(ctx); err != nil || deleted != 1 {
		t.Errorf("DeleteStale() = %d, %v, want the one stale count", deleted, err)
	}
	for range throttle.FreeAttempts {
		if got, err := logins.Attempt(ctx, email); err != nil || !got {
			t.Fatalf("Attempt() after a quiet hour = %v, %v, want the free attempts back", got, err)
		}
	}
	if deleted, err := logins.DeleteStale(ctx); err != nil || deleted != 0 {
		t.Errorf("DeleteStale() = %d, %v, want a count in use left alone", deleted, err)
	}
}

// Attempts sent at the same moment take turns: past the free ones, one is
// let through and the others are refused, instead of all passing before any
// is counted.
func TestAttemptsAtTheSameMomentTakeTurns(t *testing.T) {
	t.Parallel()
	logins, _ := newThrottle(t)
	ctx := t.Context()
	const email, burst = "ada@example.com", 20

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		allowed int
	)
	for range burst {
		wg.Go(func() {
			ok, err := logins.Attempt(ctx, email)
			if err != nil {
				t.Errorf("Attempt() = %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if ok {
				allowed++
			}
		})
	}
	wg.Wait()

	if allowed != throttle.FreeAttempts {
		t.Errorf("%d of %d attempts at once were let through, want the %d free ones", allowed, burst, throttle.FreeAttempts)
	}
}
