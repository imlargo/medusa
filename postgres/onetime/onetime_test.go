package onetime_test

import (
	"bytes"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres/onetime"
	"github.com/imlargo/medusa/postgres/pgtest"
)

var noMigrations = fstest.MapFS{"00001_init.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}

func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := pgtest.New(t, noMigrations)
	for range 2 { // idempotent: a second deploy changes nothing
		if err := onetime.Install(t.Context(), pool); err != nil {
			t.Fatalf("Install() = %v", err)
		}
	}
	return pool
}

// expireAll moves every value's time into the past.
func expireAll(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), "UPDATE medusa_one_time SET expires_at = now() - interval '1 second'"); err != nil {
		t.Fatalf("expire: %v", err)
	}
}

func TestAValueIsTakenOnce(t *testing.T) {
	t.Parallel()
	store := onetime.New(newPool(t), "tickets")
	ctx := t.Context()

	if _, found, err := store.Take(ctx, "abc"); err != nil || found {
		t.Fatalf("Take() of a key nobody put = %v, %v, want not found", found, err)
	}
	if err := store.Put(ctx, "abc", []byte("ada"), time.Minute); err != nil {
		t.Fatalf("Put() = %v", err)
	}
	value, found, err := store.Take(ctx, "abc")
	if err != nil || !found || string(value) != "ada" {
		t.Fatalf("Take() = %q, %v, %v, want the value that was put", value, found, err)
	}
	if _, found, err := store.Take(ctx, "abc"); err != nil || found {
		t.Errorf("second Take() = %v, %v, want not found", found, err)
	}
}

func TestPutReplacesTheValueUnderAKey(t *testing.T) {
	t.Parallel()
	store := onetime.New(newPool(t), "tickets")
	ctx := t.Context()

	for _, value := range []string{"first", "second"} {
		if err := store.Put(ctx, "abc", []byte(value), time.Minute); err != nil {
			t.Fatalf("Put(%s) = %v", value, err)
		}
	}
	if value, found, err := store.Take(ctx, "abc"); err != nil || !found || string(value) != "second" {
		t.Errorf("Take() = %q, %v, %v, want the value put last", value, found, err)
	}
}

// Two stores on one table are apart: the ticket of a stream does not open
// a socket.
func TestStoresWithDifferentPrefixesDoNotShareKeys(t *testing.T) {
	t.Parallel()
	pool := newPool(t)
	streams, sockets := onetime.New(pool, "stream.tickets"), onetime.New(pool, "socket.tickets")
	ctx := t.Context()

	if err := streams.Put(ctx, "abc", []byte("ada"), time.Minute); err != nil {
		t.Fatalf("Put() = %v", err)
	}
	if _, found, err := sockets.Take(ctx, "abc"); err != nil || found {
		t.Errorf("Take() from the store of another prefix = %v, %v, want not found", found, err)
	}
	if _, found, err := streams.Take(ctx, "abc"); err != nil || !found {
		t.Errorf("Take() from its own store = %v, %v, want found", found, err)
	}
}

// The key is often the secret a client presents. The table holds its hash,
// so a read of the table gives nobody a ticket.
func TestTheTableDoesNotHoldTheKey(t *testing.T) {
	t.Parallel()
	pool := newPool(t)
	ctx := t.Context()
	const secret = "a-ticket-only-its-client-has"

	if err := onetime.New(pool, "tickets").Put(ctx, secret, []byte("ada"), time.Minute); err != nil {
		t.Fatalf("Put() = %v", err)
	}
	var key []byte
	if err := pool.QueryRow(ctx, "SELECT key FROM medusa_one_time").Scan(&key); err != nil {
		t.Fatalf("read the table: %v", err)
	}
	if bytes.Contains(key, []byte(secret)) || len(key) != 32 {
		t.Errorf("the table holds %q, want the SHA-256 of the key", key)
	}
}

func TestAnExpiredValueIsNotTakenAndIsPurged(t *testing.T) {
	t.Parallel()
	pool := newPool(t)
	store := onetime.New(pool, "tickets")
	ctx := t.Context()

	for _, key := range []string{"taken-late", "never-taken"} {
		if err := store.Put(ctx, key, []byte("ada"), time.Minute); err != nil {
			t.Fatalf("Put() = %v", err)
		}
	}
	expireAll(t, pool)
	if err := store.Put(ctx, "in-time", []byte("ada"), time.Minute); err != nil {
		t.Fatalf("Put() = %v", err)
	}

	if _, found, err := store.Take(ctx, "taken-late"); err != nil || found {
		t.Errorf("Take() of an expired value = %v, %v, want not found", found, err)
	}
	if purged, err := onetime.Purge(ctx, pool); err != nil || purged != 1 {
		t.Errorf("Purge() = %d, %v, want the one expired value nobody took", purged, err)
	}
	if _, found, err := store.Take(ctx, "in-time"); err != nil || !found {
		t.Errorf("Take() after the purge = %v, %v, want the value that is in time", found, err)
	}
}

func TestPutRefusesATTLThatIsNotPositive(t *testing.T) {
	t.Parallel()
	store := onetime.New(newPool(t), "tickets")

	for _, ttl := range []time.Duration{0, -time.Second} {
		if err := store.Put(t.Context(), "abc", []byte("ada"), ttl); err == nil {
			t.Errorf("Put() with a ttl of %s = nil, want an error", ttl)
		}
	}
}

// A value may be empty or binary: it comes back as it was put.
func TestAValueComesBackAsItWasPut(t *testing.T) {
	t.Parallel()
	store := onetime.New(newPool(t), "tickets")
	ctx := t.Context()

	for name, value := range map[string][]byte{"empty": nil, "binary": {0, 1, 2, 0xff}} {
		if err := store.Put(ctx, name, value, time.Minute); err != nil {
			t.Fatalf("Put(%s) = %v", name, err)
		}
		got, found, err := store.Take(ctx, name)
		if err != nil || !found || !bytes.Equal(got, value) {
			t.Errorf("Take(%s) = %v, %v, %v, want %v", name, got, found, err, value)
		}
	}
}

// Of the requests that present one ticket at the same moment, one opens
// the stream.
func TestTakesAtTheSameMomentGiveTheValueToOne(t *testing.T) {
	t.Parallel()
	store := onetime.New(newPool(t), "tickets")
	ctx := t.Context()
	const takers = 8

	if err := store.Put(ctx, "abc", []byte("ada"), time.Minute); err != nil {
		t.Fatalf("Put() = %v", err)
	}
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		got int
	)
	for range takers {
		wg.Go(func() {
			_, found, err := store.Take(ctx, "abc")
			if err != nil {
				t.Errorf("Take() = %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if found {
				got++
			}
		})
	}
	wg.Wait()
	if got != 1 {
		t.Errorf("%d of %d takes at once got the value, want 1", got, takers)
	}
}

func TestNewPanicsOnAPrefixThatCannotPartKeys(t *testing.T) {
	t.Parallel()
	for name, prefix := range map[string]string{"an empty prefix": "", "a prefix with a NUL": "a\x00b"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("New() with %s did not panic", name)
				}
			}()
			onetime.New(nil, prefix)
		}()
	}
}
