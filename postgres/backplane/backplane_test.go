package backplane

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres/pgtest"
)

var noMigrations = fstest.MapFS{"00001_init.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}

func newPlane(t *testing.T, opts ...Option) (*Backplane, *pgxpool.Pool) {
	t.Helper()
	pool := pgtest.New(t, noMigrations)
	for range 2 { // idempotent: a second deploy changes nothing
		if err := Install(t.Context(), pool); err != nil {
			t.Fatalf("Install() = %v", err)
		}
	}
	return New(pool, slog.New(slog.DiscardHandler), "sockets", opts...), pool
}

// subscribe listens as replica until the test ends, and returns what it
// receives.
func subscribe(t *testing.T, plane *Backplane, replica string) (received chan []byte, stop func()) {
	t.Helper()
	received = make(chan []byte, 16)
	stop, err := plane.Subscribe(t.Context(), replica, func(payload []byte) { received <- payload })
	if err != nil {
		t.Fatalf("Subscribe(%s) = %v", replica, err)
	}
	t.Cleanup(stop)
	return received, stop
}

func receive(t *testing.T, from chan []byte) []byte {
	t.Helper()
	select {
	case payload := <-from:
		return payload
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was received")
		return nil
	}
}

// count returns the rows of a table of the backplane.
func count(t *testing.T, pool *pgxpool.Pool, table string) (n int) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBackplaneSaysWhichReplicaHoldsAKey(t *testing.T) {
	t.Parallel()
	plane, _ := newPlane(t)
	ctx := t.Context()

	if _, found, err := plane.Locate(ctx, "ada"); err != nil || found {
		t.Fatalf("Locate before any claim = found %v, %v, want not found", found, err)
	}

	previous, err := plane.Claim(ctx, "ada", "one", time.Minute)
	if err != nil || previous != "" {
		t.Fatalf("the first Claim = %q, %v, want no previous holder", previous, err)
	}
	if holder, found, err := plane.Locate(ctx, "ada"); err != nil || !found || holder != "one" {
		t.Fatalf("Locate = %q, %v, %v, want one", holder, found, err)
	}

	// Whoever claims takes the key, and hears who had it.
	previous, err = plane.Claim(ctx, "ada", "two", time.Minute)
	if err != nil || previous != "one" {
		t.Fatalf("the second Claim = %q, %v, want one as the previous holder", previous, err)
	}

	// The holder that lost the key neither keeps it nor removes it.
	if held, err := plane.Renew(ctx, "ada", "one", time.Minute); err != nil || held {
		t.Fatalf("Renew by the holder that lost the key = %v, %v, want false", held, err)
	}
	if err := plane.Release(ctx, "ada", "one"); err != nil {
		t.Fatalf("Release by the holder that lost the key: %v", err)
	}
	if holder, _, _ := plane.Locate(ctx, "ada"); holder != "two" {
		t.Fatalf("after the loser's Renew and Release the key is held by %q, want two", holder)
	}

	if held, err := plane.Renew(ctx, "ada", "two", time.Minute); err != nil || !held {
		t.Fatalf("Renew by the holder = %v, %v, want true", held, err)
	}
	if err := plane.Release(ctx, "ada", "two"); err != nil {
		t.Fatalf("Release by the holder: %v", err)
	}
	if _, found, _ := plane.Locate(ctx, "ada"); found {
		t.Fatal("the key is still held after its holder released it")
	}

	// A key nobody holds is taken by a renewal.
	if held, err := plane.Renew(ctx, "ada", "one", time.Minute); err != nil || !held {
		t.Fatalf("Renew of a key nobody holds = %v, %v, want true", held, err)
	}
	if holder, _, _ := plane.Locate(ctx, "ada"); holder != "one" {
		t.Fatalf("after the renewal the key is held by %q, want one", holder)
	}
}

// A claim that ran out is nobody's: it is not located, a renewal by another
// holder takes it, the next claim hears of no previous holder, and the
// purge removes its row.
func TestAClaimThatRanOutIsNobodys(t *testing.T) {
	t.Parallel()
	plane, pool := newPlane(t)
	ctx := t.Context()

	expire := func(key string) {
		t.Helper()
		tag, err := pool.Exec(ctx, "UPDATE medusa_ws_claims SET expires_at = now() - interval '1 second' WHERE key = $1", key)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("expire %s = %d rows, %v", key, tag.RowsAffected(), err)
		}
	}

	for _, key := range []string{"ada", "grace", "linus", "ken"} {
		if _, err := plane.Claim(ctx, key, "one", time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	expire("ada")
	expire("grace")
	expire("linus")

	if _, found, err := plane.Locate(ctx, "ada"); err != nil || found {
		t.Errorf("Locate of a claim that ran out = found %v, %v, want not found", found, err)
	}
	if previous, err := plane.Claim(ctx, "ada", "two", time.Minute); err != nil || previous != "" {
		t.Errorf("Claim over one that ran out = %q, %v, want no previous holder", previous, err)
	}
	if held, err := plane.Renew(ctx, "grace", "two", time.Minute); err != nil || !held {
		t.Errorf("Renew of a key whose claim ran out, by another holder = %v, %v, want it taken", held, err)
	}

	if err := plane.purge(ctx); err != nil {
		t.Fatalf("purge() = %v", err)
	}
	if n := count(t, pool, "medusa_ws_claims"); n != 3 {
		t.Errorf("%d claims after the purge, want the three that are held: linus ran out", n)
	}
	if _, found, _ := plane.Locate(ctx, "ken"); !found {
		t.Error("the purge removed a claim that is held")
	}

	if _, err := plane.Claim(ctx, "ada", "one", 0); err == nil {
		t.Error("a claim that never expires was accepted")
	}
	if _, err := plane.Renew(ctx, "ada", "one", 0); err == nil {
		t.Error("a renewal that never expires was accepted")
	}
}

// Of the claims that arrive together for one key, every one but the first
// hears of a holder before it: no connection is displaced without its hub
// being told.
func TestClaimsAtTheSameMomentEachHearOfTheOneBefore(t *testing.T) {
	t.Parallel()
	plane, _ := newPlane(t)

	const claims = 8
	var (
		first atomic.Int64
		all   sync.WaitGroup
		start = make(chan struct{})
	)
	for i := range claims {
		all.Go(func() {
			<-start
			previous, err := plane.Claim(t.Context(), "ada", strings.Repeat("h", i+1), time.Minute)
			if err != nil {
				t.Errorf("Claim() = %v", err)
			}
			if previous == "" {
				first.Add(1)
			}
		})
	}
	close(start)
	all.Wait()

	if first.Load() != 1 {
		t.Errorf("%d claims heard of no holder before them, want only the first", first.Load())
	}
}

// Backplanes with different names share the tables and nothing else.
func TestBackplanesWithDifferentNamesDoNotMeet(t *testing.T) {
	t.Parallel()
	sockets, pool := newPlane(t)
	calls := New(pool, slog.New(slog.DiscardHandler), "calls")
	ctx := t.Context()

	if _, err := sockets.Claim(ctx, "ada", "one", time.Minute); err != nil {
		t.Fatal(err)
	}
	if previous, err := calls.Claim(ctx, "ada", "two", time.Minute); err != nil || previous != "" {
		t.Errorf("Claim on another backplane = %q, %v, want no previous holder", previous, err)
	}
	if holder, _, _ := sockets.Locate(ctx, "ada"); holder != "one" {
		t.Errorf("the key is held by %q on the first backplane, want one", holder)
	}

	forSockets, _ := subscribe(t, sockets, "replica")
	forCalls, _ := subscribe(t, calls, "replica")
	if err := calls.Publish(ctx, "replica", []byte("a call")); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, forCalls); string(got) != "a call" {
		t.Errorf("the replica of calls got %q", got)
	}
	select {
	case got := <-forSockets:
		t.Errorf("the replica of sockets got %q, published to another backplane", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestBackplaneDeliversToTheReplicaPublishedTo(t *testing.T) {
	t.Parallel()
	plane, _ := newPlane(t)
	ctx := t.Context()

	// The name of a replica is the hub's choice, and can be longer than a
	// channel of Postgres.
	long := strings.Repeat("replica-", 20)
	one, stopOne := subscribe(t, plane, long)
	two, _ := subscribe(t, plane, "two")

	if err := plane.Publish(ctx, long, []byte("for one")); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := plane.Publish(ctx, "nobody", []byte("for nobody")); err != nil {
		t.Fatalf("Publish to a replica nobody is: %v", err)
	}
	if got := receive(t, one); string(got) != "for one" {
		t.Errorf("one got %q, want its message", got)
	}
	select {
	case got := <-two:
		t.Errorf("two got %q, which was not published to it", got)
	case <-time.After(100 * time.Millisecond):
	}

	// Bytes arrive as they were sent, and in the order they were sent.
	binary := []byte{0, 1, 2, 0xff, 0xfe, '\n', 0}
	for _, payload := range [][]byte{binary, {}, []byte("last")} {
		if err := plane.Publish(ctx, "two", payload); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}
	for _, want := range [][]byte{binary, {}, []byte("last")} {
		if got := receive(t, two); !bytes.Equal(got, want) {
			t.Errorf("two got %q, want %q", got, want)
		}
	}

	// After stop nothing is delivered, and stopping twice is safe.
	stopOne()
	stopOne()
	if err := plane.Publish(ctx, long, []byte("too late")); err != nil {
		t.Fatalf("Publish after stop: %v", err)
	}
	select {
	case got := <-one:
		t.Errorf("one got %q after it stopped", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// A message longer than a notification waits in a table for its replica,
// which removes it as it reads it. One nobody reads is purged.
func TestAMessageTooLongForANotificationStillArrives(t *testing.T) {
	t.Parallel()
	plane, pool := newPlane(t)
	ctx := t.Context()
	received, _ := subscribe(t, plane, "one")

	for _, size := range []int{maxInline, maxInline + 1, 8000, 1 << 20} {
		payload := bytes.Repeat([]byte{0xa5}, size)
		if err := plane.Publish(ctx, "one", payload); err != nil {
			t.Fatalf("Publish of %d bytes: %v", size, err)
		}
		if got := receive(t, received); !bytes.Equal(got, payload) {
			t.Errorf("a message of %d bytes arrived as %d bytes", size, len(got))
		}
	}
	if n := count(t, pool, "medusa_ws_messages"); n != 0 {
		t.Errorf("%d stored messages are left after they were read, want none", n)
	}

	if err := plane.Publish(ctx, "nobody", bytes.Repeat([]byte{1}, 9000)); err != nil {
		t.Fatal(err)
	}
	if err := plane.purge(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, "medusa_ws_messages"); n != 1 {
		t.Fatalf("%d stored messages after a purge, want the one that was just sent", n)
	}
	if _, err := pool.Exec(ctx, "UPDATE medusa_ws_messages SET created_at = now() - interval '1 hour'"); err != nil {
		t.Fatal(err)
	}
	if err := plane.purge(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, "medusa_ws_messages"); n != 0 {
		t.Errorf("%d stored messages after the purge of an old one, want none", n)
	}
}

// The connection a replica listens on is opened again when it drops, and
// what is published after that arrives.
func TestASubscriptionSurvivesItsConnection(t *testing.T) {
	t.Parallel()

	var dialed atomic.Int64
	var pool *pgxpool.Pool
	plane, pool := newPlane(t, WithConnect(func(ctx context.Context) (*pgx.Conn, error) {
		dialed.Add(1)
		return pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	}))
	ctx := t.Context()
	received, _ := subscribe(t, plane, "one")

	tag, err := pool.Exec(ctx, `
		SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid() AND query LIKE 'LISTEN %'`)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("ending the listening connection = %d rows, %v", tag.RowsAffected(), err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for dialed.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the connection was not opened again")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Dialed is not listening yet: publish until one arrives.
	for {
		if err := plane.Publish(ctx, "one", []byte("after")); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-received:
			if string(got) != "after" {
				t.Errorf("got %q after the reconnection", got)
			}
			return
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing arrived after the reconnection")
		}
	}
}

// Subscribe returns once the database listens, and gives up with its
// context when it cannot.
func TestSubscribeGivesUpWithItsContext(t *testing.T) {
	t.Parallel()
	plane, _ := newPlane(t, WithConnect(func(ctx context.Context) (*pgx.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}))

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	stop, err := plane.Subscribe(ctx, "one", func([]byte) {})
	if err == nil {
		stop()
		t.Fatal("Subscribe() with no way to the database = nil, want an error")
	}
}

func TestNewRefusesWhatItCannotWorkWith(t *testing.T) {
	t.Parallel()
	_, pool := newPlane(t)

	for name, build := range map[string]func(){
		"no pool": func() { New(nil, nil, "sockets") },
		"no name": func() { New(pool, nil, "") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("New with %s did not panic", name)
				}
			}()
			build()
		}()
	}
}

// What a replica cannot read is dropped, never handed on: a notification of
// another version, one that is not base64, a stored message that is gone.
func TestANotificationThatCannotBeReadIsNotAMessage(t *testing.T) {
	t.Parallel()
	plane, _ := newPlane(t)

	for name, notification := range map[string]string{
		"nothing":            "",
		"an unknown kind":    "zabc",
		"not base64":         "i***",
		"an id not a number": "sabc",
	} {
		if payload, found, err := plane.read(t.Context(), notification); err == nil || found {
			t.Errorf("read(%s) = %q, %v, %v, want an error", name, payload, found, err)
		}
	}
	if payload, found, err := plane.read(t.Context(), "s424242"); err != nil || found {
		t.Errorf("read of a stored message that is gone = %q, %v, %v, want not found and no error", payload, found, err)
	}
}

// stop returns when the handler that is running has returned.
func TestStopWaitsForTheHandlerThatIsRunning(t *testing.T) {
	t.Parallel()
	plane, _ := newPlane(t)

	running, release := make(chan struct{}), make(chan struct{})
	var finished atomic.Bool
	stop, err := plane.Subscribe(t.Context(), "one", func([]byte) {
		close(running)
		<-release
		finished.Store(true)
	})
	if err != nil {
		t.Fatal(err)
	}
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		free()
		stop()
	})
	if err := plane.Publish(t.Context(), "one", []byte("slow")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-running:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler never ran")
	}

	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("stop returned while the handler was running")
	case <-time.After(100 * time.Millisecond):
	}
	free()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("stop did not return after the handler did")
	}
	if !finished.Load() {
		t.Error("stop returned before the handler did")
	}
}
