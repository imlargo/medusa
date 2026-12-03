package throttle_test

import (
	"context"
	"strings"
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

// try is a sign-in from a client the account does not know: whether it may
// try a password.
func try(ctx context.Context, logins *throttle.Throttle, email string) (bool, error) {
	turn, err := logins.Attempt(ctx, email, "")
	return turn.Allowed, err
}

// exhaust uses up the free attempts of the strangers of an account.
func exhaust(t *testing.T, logins *throttle.Throttle, email string) {
	t.Helper()
	for range throttle.FreeAttempts {
		if _, err := try(t.Context(), logins, email); err != nil {
			t.Fatal(err)
		}
	}
	if allowed, err := try(t.Context(), logins, email); err != nil || allowed {
		t.Fatalf("Attempt() of a stranger past the free attempts = %v, %v, want it to wait", allowed, err)
	}
}

func TestAnAccountWaitsLongerAfterEachFailure(t *testing.T) {
	t.Parallel()
	logins, at := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	attempt := func(want bool, when string) {
		t.Helper()
		if got, err := try(ctx, logins, email); err != nil || got != want {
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
	if got, err := try(ctx, logins, "grace@example.com"); err != nil || !got {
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

	for range throttle.FreeAttempts - 1 {
		if _, err := try(ctx, logins, email); err != nil {
			t.Fatal(err)
		}
	}
	turn, err := logins.Attempt(ctx, email, "")
	if err != nil || !turn.Allowed || turn.Known {
		t.Fatalf("Attempt() = %+v, %v, want a stranger's last free attempt", turn, err)
	}
	if err := logins.Succeeded(ctx, turn); err != nil {
		t.Fatalf("Succeeded() = %v", err)
	}
	for range throttle.FreeAttempts {
		if got, err := try(ctx, logins, email); err != nil || !got {
			t.Fatalf("Attempt() after a success = %v, %v, want the free attempts back", got, err)
		}
	}
}

func TestTheCountStartsOverAfterAQuietDay(t *testing.T) {
	t.Parallel()
	logins, at := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	// Past the free attempts, so the account has a wait to lose.
	for range throttle.FreeAttempts + 3 {
		if _, err := try(ctx, logins, email); err != nil {
			t.Fatal(err)
		}
		at.Advance(time.Minute)
	}

	at.Advance(throttle.Quiet - time.Hour)
	if _, err := try(ctx, logins, email); err != nil {
		t.Fatal(err)
	}
	at.Advance(time.Second)
	if got, err := try(ctx, logins, email); err != nil || got {
		t.Fatalf("Attempt() a second after a failure, short of a quiet day = %v, %v, want it to wait", got, err)
	}

	// Nothing deleted the count: it is the attempt that starts it over.
	at.Advance(throttle.Quiet)
	for range throttle.FreeAttempts {
		if got, err := try(ctx, logins, email); err != nil || !got {
			t.Fatalf("Attempt() after a quiet day = %v, %v, want the free attempts back", got, err)
		}
	}
}

func TestStaleCountsAreDeleted(t *testing.T) {
	t.Parallel()
	logins, at := newThrottle(t)
	ctx := t.Context()

	for _, email := range []string{"ada@example.com", "grace@example.com"} {
		if _, err := try(ctx, logins, email); err != nil {
			t.Fatal(err)
		}
	}
	at.Advance(throttle.Quiet - time.Second)
	if _, err := try(ctx, logins, "grace@example.com"); err != nil {
		t.Fatal(err)
	}
	if deleted, err := logins.DeleteStale(ctx); err != nil || deleted != 0 {
		t.Errorf("DeleteStale() short of a quiet day = %d, %v, want nothing deleted", deleted, err)
	}

	at.Advance(2 * time.Second)
	if deleted, err := logins.DeleteStale(ctx); err != nil || deleted != 1 {
		t.Errorf("DeleteStale() = %d, %v, want the one stale count and not the one in use", deleted, err)
	}
	if deleted, err := logins.DeleteStale(ctx); err != nil || deleted != 0 {
		t.Errorf("DeleteStale() again = %d, %v, want nothing left to delete", deleted, err)
	}
}

// A failure stamped by a replica whose clock is ahead must not cost the
// account one of its free attempts on a replica that is behind.
func TestAFreeAttemptIsNotRefusedByASkewedClock(t *testing.T) {
	t.Parallel()
	logins, at := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	if _, err := try(ctx, logins, email); err != nil {
		t.Fatal(err)
	}
	at.Advance(-30 * time.Second)
	if got, err := try(ctx, logins, email); err != nil || !got {
		t.Errorf("Attempt() on a clock behind the last failure = %v, %v, want a free attempt allowed", got, err)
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
			ok, err := try(ctx, logins, email)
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

// Someone guesses at an account without pause. A client that signed in to
// it before is counted apart, so its sign-in does not wait for theirs; a
// token of another account, or one nobody issued, counts with the strangers.
func TestAKnownClientDoesNotWaitForTheGuessesOfStrangers(t *testing.T) {
	t.Parallel()
	logins, _ := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	device, err := logins.Remember(ctx, email)
	if err != nil || device == "" {
		t.Fatalf("Remember() = %q, %v, want a device token", device, err)
	}
	another, err := logins.Remember(ctx, "mallory@example.com")
	if err != nil {
		t.Fatalf("Remember() = %v", err)
	}
	exhaust(t, logins, email)

	for name, presented := range map[string]string{
		"the token of another account": another,
		"a token nobody issued":        "made-up",
		"a token too long to be one":   strings.Repeat("x", throttle.MaxDeviceToken+1),
	} {
		if turn, err := logins.Attempt(ctx, email, presented); err != nil || turn.Allowed || turn.Known {
			t.Errorf("Attempt() with %s = %+v, %v, want it to wait with the strangers", name, turn, err)
		}
	}

	turn, err := logins.Attempt(ctx, email, device)
	if err != nil || !turn.Allowed || !turn.Known {
		t.Fatalf("Attempt() of the known client = %+v, %v, want it allowed", turn, err)
	}
	if err := logins.Succeeded(ctx, turn); err != nil {
		t.Fatalf("Succeeded() = %v", err)
	}
	// Its success gave the strangers nothing back.
	if allowed, err := try(ctx, logins, email); err != nil || allowed {
		t.Errorf("Attempt() of a stranger after the known client signed in = %v, %v, want it still waiting", allowed, err)
	}
}

// A device token is not a way around the count: the client that holds one
// waits after its own failures, and the strangers do not wait for those.
func TestAKnownClientWaitsAfterItsOwnFailures(t *testing.T) {
	t.Parallel()
	logins, at := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	device, err := logins.Remember(ctx, email)
	if err != nil {
		t.Fatalf("Remember() = %v", err)
	}
	for range throttle.FreeAttempts {
		if turn, err := logins.Attempt(ctx, email, device); err != nil || !turn.Allowed {
			t.Fatalf("Attempt() within the free attempts = %+v, %v", turn, err)
		}
	}
	if turn, err := logins.Attempt(ctx, email, device); err != nil || turn.Allowed || !turn.Known {
		t.Fatalf("Attempt() of the known client past its free attempts = %+v, %v, want it to wait", turn, err)
	}
	if allowed, err := try(ctx, logins, email); err != nil || !allowed {
		t.Errorf("Attempt() of a stranger = %v, %v, want it not to wait for the failures of the device", allowed, err)
	}

	at.Advance(throttle.Delay(throttle.FreeAttempts))
	if turn, err := logins.Attempt(ctx, email, device); err != nil || !turn.Allowed {
		t.Errorf("Attempt() of the known client after its wait = %+v, %v, want it allowed", turn, err)
	}
}

// An account keeps its newest clients, and one is forgotten when no sign-in
// presented its token for long enough.
func TestAnAccountKeepsItsNewestDevicesForAWhile(t *testing.T) {
	t.Parallel()
	logins, at := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	known := func(device string) bool {
		t.Helper()
		turn, err := logins.Attempt(ctx, email, device)
		if err != nil {
			t.Fatalf("Attempt() = %v", err)
		}
		if turn.Allowed {
			if err := logins.Succeeded(ctx, turn); err != nil {
				t.Fatalf("Succeeded() = %v", err)
			}
		}
		return turn.Known
	}

	var devices []string
	for range throttle.MaxDevices + 1 {
		device, err := logins.Remember(ctx, email)
		if err != nil {
			t.Fatalf("Remember() = %v", err)
		}
		devices = append(devices, device)
		at.Advance(time.Minute)
	}
	if known(devices[0]) {
		t.Errorf("the oldest of %d devices is still known, want the %d newest kept", len(devices), throttle.MaxDevices)
	}
	newest := devices[len(devices)-1]
	if !known(devices[1]) || !known(newest) {
		t.Errorf("a device within the %d newest is not known", throttle.MaxDevices)
	}

	// The sign-in above kept both for DeviceTTL more. One presents its
	// token again halfway, the other does not.
	at.Advance(throttle.DeviceTTL / 2)
	if !known(newest) {
		t.Fatalf("a device is not known halfway through its time")
	}
	at.Advance(throttle.DeviceTTL/2 + time.Minute)
	if known(devices[1]) {
		t.Errorf("a device nobody presented for %s is still known", throttle.DeviceTTL)
	}
	if !known(newest) {
		t.Errorf("a device presented %s ago is not known", throttle.DeviceTTL/2)
	}
	if deleted, err := logins.DeleteStale(ctx); err != nil || deleted != throttle.MaxDevices-1 {
		t.Errorf("DeleteStale() = %d, %v, want the %d devices that expired deleted", deleted, err, throttle.MaxDevices-1)
	}
	if !known(newest) {
		t.Errorf("the purge deleted a device that has not expired")
	}
}

// The owner took the account back: the clients it knew are forgotten with
// the old password, the strangers' wait ends, and the proof of the client
// that did it is that client's device token.
func TestARecoveredAccountKnowsOnlyTheClientThatRecoveredIt(t *testing.T) {
	t.Parallel()
	logins, _ := newThrottle(t)
	ctx := t.Context()
	const email, proof = "ada@example.com", "the-token-of-the-reset-link"

	before, err := logins.Remember(ctx, email)
	if err != nil {
		t.Fatalf("Remember() = %v", err)
	}
	exhaust(t, logins, email)

	if err := logins.Recovered(ctx, email, proof); err != nil {
		t.Fatalf("Recovered() = %v", err)
	}
	if turn, err := logins.Attempt(ctx, email, before); err != nil || turn.Known {
		t.Errorf("Attempt() with a device from before the recovery = %+v, %v, want it forgotten", turn, err)
	}
	// The guesses go on and take the free attempts the recovery gave back
	// (one went to the sign-in above).
	for range throttle.FreeAttempts {
		if _, err := try(ctx, logins, email); err != nil {
			t.Fatal(err)
		}
	}
	if turn, err := logins.Attempt(ctx, email, proof); err != nil || !turn.Allowed || !turn.Known {
		t.Errorf("Attempt() with the proof of the recovery = %+v, %v, want it known and allowed", turn, err)
	}

	// Without a proof nothing is known, and nothing fails.
	if err := logins.Recovered(ctx, email, ""); err != nil {
		t.Fatalf("Recovered() without a proof = %v", err)
	}
	if turn, err := logins.Attempt(ctx, email, proof); err != nil || turn.Known {
		t.Errorf("Attempt() with the proof of an earlier recovery = %+v, %v, want it forgotten", turn, err)
	}
}

// The password checks of a signed-in caller have a count of their own: they
// wait after their own failures, and neither slow the sign-ins nor are
// slowed by them.
func TestPasswordChecksOfASignedInCallerAreCountedApart(t *testing.T) {
	t.Parallel()
	logins, _ := newThrottle(t)
	ctx := t.Context()
	const email = "ada@example.com"

	exhaust(t, logins, email)
	var last throttle.Turn
	for range throttle.FreeAttempts {
		turn, err := logins.Reauth(ctx, email)
		if err != nil || !turn.Allowed || turn.Known {
			t.Fatalf("Reauth() while the sign-ins wait = %+v, %v, want it allowed", turn, err)
		}
		last = turn
	}
	if turn, err := logins.Reauth(ctx, email); err != nil || turn.Allowed {
		t.Fatalf("Reauth() past its free attempts = %+v, %v, want it to wait", turn, err)
	}
	if turn, err := logins.Reauth(ctx, "grace@example.com"); err != nil || !turn.Allowed {
		t.Errorf("Reauth() of another account = %+v, %v, want it allowed", turn, err)
	}

	// A right password starts that count over, and gives the strangers at
	// the sign-in nothing back.
	if err := logins.Succeeded(ctx, last); err != nil {
		t.Fatalf("Succeeded() = %v", err)
	}
	if turn, err := logins.Reauth(ctx, email); err != nil || !turn.Allowed {
		t.Errorf("Reauth() after a success = %+v, %v, want it allowed", turn, err)
	}
	if allowed, err := try(ctx, logins, email); err != nil || allowed {
		t.Errorf("Attempt() of a stranger after a password check succeeded = %v, %v, want it still waiting", allowed, err)
	}
}

// Forget makes every client of an account a stranger, and no other
// account's. Moved takes them to a new address and leaves none behind, nor
// any that was known under the new address before.
func TestTheDevicesOfAnAccountAreForgottenOrMoved(t *testing.T) {
	t.Parallel()
	logins, _ := newThrottle(t)
	ctx := t.Context()
	known := func(email, device string) bool {
		t.Helper()
		turn, err := logins.Attempt(ctx, email, device)
		if err != nil {
			t.Fatalf("Attempt() = %v", err)
		}
		return turn.Known
	}
	remember := func(email string) string {
		t.Helper()
		device, err := logins.Remember(ctx, email)
		if err != nil {
			t.Fatalf("Remember() = %v", err)
		}
		return device
	}

	ada, grace := remember("ada@example.com"), remember("grace@example.com")
	if err := logins.Forget(ctx, "ada@example.com"); err != nil {
		t.Fatalf("Forget() = %v", err)
	}
	if known("ada@example.com", ada) || !known("grace@example.com", grace) {
		t.Errorf("after Forget() the account's device is known, or another account's is not")
	}

	// Someone had the new address before and left a device under it.
	stale := remember("grace@new.example.com")
	if err := logins.Moved(ctx, "grace@example.com", "grace@new.example.com"); err != nil {
		t.Fatalf("Moved() = %v", err)
	}
	if !known("grace@new.example.com", grace) {
		t.Errorf("the device is not known under the new address")
	}
	if known("grace@example.com", grace) {
		t.Errorf("the device is still known under the old address")
	}
	if known("grace@new.example.com", stale) {
		t.Errorf("a device that was under the new address before the move is still known")
	}
}
