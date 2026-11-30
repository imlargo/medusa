package idempotency_test

import (
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres/idempotency"
	"github.com/imlargo/medusa/postgres/pgtest"
)

var noMigrations = fstest.MapFS{"00001_init.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}

func newStore(t *testing.T) (*idempotency.Store, *pgxpool.Pool) {
	t.Helper()
	pool := pgtest.New(t, noMigrations)
	for range 2 { // idempotent: a second deploy changes nothing
		if err := idempotency.Install(t.Context(), pool); err != nil {
			t.Fatalf("Install() = %v", err)
		}
	}
	return idempotency.New(pool), pool
}

// expire moves a key's time into the past, as if its lock or its keep time
// had run out.
func expire(t *testing.T, pool *pgxpool.Pool, key string) {
	t.Helper()
	tag, err := pool.Exec(t.Context(), "UPDATE medusa_idempotency_keys SET expires_at = now() - interval '1 second' WHERE key = $1", key)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expire %s: %v (%d rows)", key, err, tag.RowsAffected())
	}
}

func TestAKeyIsClaimedOnceAndAnswersWithItsResponse(t *testing.T) {
	t.Parallel()
	store, _ := newStore(t)
	ctx := t.Context()

	claimed, _, _, err := store.Claim(ctx, "ada", "k1", "first", "fp", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("first Claim() = %v, %v, want claimed", claimed, err)
	}

	claimed, fingerprint, response, err := store.Claim(ctx, "ada", "k1", "second", "fp", time.Minute)
	if err != nil || claimed || fingerprint != "fp" || response != nil {
		t.Fatalf("Claim() while running = %v, %q, %q, %v; want not claimed, the fingerprint and no response", claimed, fingerprint, response, err)
	}

	if err := store.Complete(ctx, "ada", "k1", "first", []byte("answer"), time.Hour); err != nil {
		t.Fatalf("Complete() = %v", err)
	}

	claimed, fingerprint, response, err = store.Claim(ctx, "ada", "k1", "third", "other", time.Minute)
	if err != nil || claimed || fingerprint != "fp" || string(response) != "answer" {
		t.Errorf("Claim() after Complete = %v, %q, %q, %v; want not claimed, the first fingerprint and its response", claimed, fingerprint, response, err)
	}
}

func TestScopesDoNotShareKeys(t *testing.T) {
	t.Parallel()
	store, _ := newStore(t)
	ctx := t.Context()

	for _, scope := range []string{"ada", "grace", ""} {
		if claimed, _, _, err := store.Claim(ctx, scope, "k1", "owner", "fp", time.Minute); err != nil || !claimed {
			t.Errorf("Claim() in scope %q = %v, %v, want claimed", scope, claimed, err)
		}
	}
}

func TestOnlyOneOfManyClaimsWins(t *testing.T) {
	t.Parallel()
	store, _ := newStore(t)
	ctx := t.Context()

	const contenders = 8
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins int
	)
	for range contenders {
		wg.Go(func() {
			claimed, _, _, err := store.Claim(ctx, "ada", "k1", "owner", "fp", time.Minute)
			if err != nil {
				t.Errorf("Claim() = %v", err)
			}
			if claimed {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if wins != 1 {
		t.Errorf("%d of %d claims won, want 1", wins, contenders)
	}
}

func TestReleaseFreesTheKey(t *testing.T) {
	t.Parallel()
	store, _ := newStore(t)
	ctx := t.Context()

	if _, _, _, err := store.Claim(ctx, "ada", "k1", "first", "fp", time.Minute); err != nil {
		t.Fatalf("Claim() = %v", err)
	}
	if err := store.Release(ctx, "ada", "k1", "first"); err != nil {
		t.Fatalf("Release() = %v", err)
	}

	if claimed, _, _, err := store.Claim(ctx, "ada", "k1", "second", "other", time.Minute); err != nil || !claimed {
		t.Errorf("Claim() after Release = %v, %v, want claimed", claimed, err)
	}
}

func TestAnExpiredKeyIsFree(t *testing.T) {
	t.Parallel()

	t.Run("a claim whose lock ended", func(t *testing.T) {
		t.Parallel()
		store, pool := newStore(t)
		ctx := t.Context()

		if _, _, _, err := store.Claim(ctx, "ada", "k1", "first", "fp", time.Minute); err != nil {
			t.Fatalf("Claim() = %v", err)
		}
		expire(t, pool, "k1")

		if claimed, _, _, err := store.Claim(ctx, "ada", "k1", "second", "fp", time.Minute); err != nil || !claimed {
			t.Fatalf("Claim() after the lock ended = %v, %v, want claimed", claimed, err)
		}

		// The first owner finishes late: the key is no longer its own.
		if err := store.Complete(ctx, "ada", "k1", "first", []byte("late"), time.Hour); err != nil {
			t.Fatalf("Complete() = %v", err)
		}
		if err := store.Release(ctx, "ada", "k1", "first"); err != nil {
			t.Fatalf("Release() = %v", err)
		}
		claimed, _, response, err := store.Claim(ctx, "ada", "k1", "third", "fp", time.Minute)
		if err != nil || claimed || response != nil {
			t.Errorf("Claim() after the late owner = %v, %q, %v; want the second owner still running", claimed, response, err)
		}
	})

	t.Run("a response past its keep time", func(t *testing.T) {
		t.Parallel()
		store, pool := newStore(t)
		ctx := t.Context()

		if _, _, _, err := store.Claim(ctx, "ada", "k1", "first", "fp", time.Minute); err != nil {
			t.Fatalf("Claim() = %v", err)
		}
		if err := store.Complete(ctx, "ada", "k1", "first", []byte("answer"), time.Hour); err != nil {
			t.Fatalf("Complete() = %v", err)
		}
		expire(t, pool, "k1")

		claimed, _, _, err := store.Claim(ctx, "ada", "k1", "second", "fp", time.Minute)
		if err != nil || !claimed {
			t.Fatalf("Claim() after the keep time = %v, %v, want claimed", claimed, err)
		}
		// The new claim starts without the old response.
		if claimed, _, response, err := store.Claim(ctx, "ada", "k1", "third", "fp", time.Minute); err != nil || claimed || response != nil {
			t.Errorf("Claim() while the new owner runs = %v, %q, %v; want no response", claimed, response, err)
		}
	})
}

func TestPurgeDeletesOnlyExpiredKeys(t *testing.T) {
	t.Parallel()
	store, pool := newStore(t)
	ctx := t.Context()

	for _, key := range []string{"running", "kept", "lock-ended", "forgotten"} {
		if _, _, _, err := store.Claim(ctx, "ada", key, "owner", "fp", time.Minute); err != nil {
			t.Fatalf("Claim(%s) = %v", key, err)
		}
	}
	for _, key := range []string{"kept", "forgotten"} {
		if err := store.Complete(ctx, "ada", key, "owner", []byte("answer"), time.Hour); err != nil {
			t.Fatalf("Complete(%s) = %v", key, err)
		}
	}
	expire(t, pool, "lock-ended")
	expire(t, pool, "forgotten")

	purged, err := store.Purge(ctx)
	if err != nil || purged != 2 {
		t.Fatalf("Purge() = %d, %v, want 2", purged, err)
	}

	var left []string
	rows, err := pool.Query(ctx, "SELECT key FROM medusa_idempotency_keys ORDER BY key")
	if err != nil {
		t.Fatalf("list keys: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatalf("scan: %v", err)
		}
		left = append(left, key)
	}
	if len(left) != 2 || left[0] != "kept" || left[1] != "running" {
		t.Errorf("keys left = %v, want [kept running]", left)
	}
}
