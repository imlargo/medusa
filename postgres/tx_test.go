package postgres_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/pgtest"
)

var notes = fstest.MapFS{"00001_notes.sql": {Data: []byte("-- +goose Up\nCREATE TABLE notes (body text PRIMARY KEY);\n")}}

// repository stands for a feature's storage: it has only the pool, and joins
// whatever transaction its context carries.
type repository struct{ pool postgres.Conn }

func (r repository) add(ctx context.Context, body string) error {
	_, err := postgres.ConnFrom(ctx, r.pool).Exec(ctx, "INSERT INTO notes (body) VALUES ($1)", body)
	return err
}

func (r repository) count(ctx context.Context) (n int, err error) {
	err = postgres.ConnFrom(ctx, r.pool).QueryRow(ctx, "SELECT count(*) FROM notes").Scan(&n)
	return n, err
}

// Two repositories that know nothing of each other share one transaction,
// because it travels in the context.
func TestTransactJoinsEveryRepositoryThatGetsItsContext(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()
	a, b := repository{pool}, repository{pool}

	failed := errors.New("the second write is refused")
	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if err := a.add(ctx, "from a"); err != nil {
			return err
		}
		if n, _ := b.count(ctx); n != 1 {
			t.Errorf("b sees %d notes inside the transaction, want a's 1", n)
		}
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("Transact() = %v, want the error fn returned", err)
	}
	if n, _ := a.count(ctx); n != 0 {
		t.Errorf("notes after a rollback = %d, want 0", n)
	}

	if err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if err := a.add(ctx, "from a"); err != nil {
			return err
		}
		return b.add(ctx, "from b")
	}); err != nil {
		t.Fatalf("Transact() = %v", err)
	}
	if n, _ := a.count(ctx); n != 2 {
		t.Errorf("notes after a commit = %d, want 2", n)
	}
}

// A function that asks for atomicity inside a caller's transaction gets a
// savepoint: its failure undoes its own writes, not the caller's.
func TestTransactInsideATransactionIsASavepoint(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()
	repo := repository{pool}

	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if err := repo.add(ctx, "outer"); err != nil {
			return err
		}

		inner := postgres.Transact(ctx, pool, func(ctx context.Context) error {
			if err := repo.add(ctx, "inner"); err != nil {
				return err
			}
			return errors.New("the inner step fails")
		})
		if inner == nil {
			t.Error("the inner Transact() = nil, want its error")
		}
		return nil // the caller carries on without the inner step
	})
	if err != nil {
		t.Fatalf("Transact() = %v", err)
	}

	if n, _ := repo.count(ctx); n != 1 {
		t.Errorf("notes = %d, want only the outer one", n)
	}
}

// A panic must not leave a transaction open, or commit half of it.
func TestTransactRollsBackOnAPanic(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()
	repo := repository{pool}

	func() {
		defer func() { _ = recover() }()
		_ = postgres.Transact(ctx, pool, func(ctx context.Context) error {
			_ = repo.add(ctx, "before the panic")
			panic("boom")
		})
	}()

	if n, _ := repo.count(ctx); n != 0 {
		t.Errorf("notes after a panic = %d, want 0", n)
	}
}

// A cache entry dropped inside the transaction could be filled again with the
// old value before the commit. Work given to AfterCommit runs when the write
// is visible to everyone, and not at all when it never happened.
func TestAfterCommitRunsOnceTheWriteIsCommitted(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()
	repo := repository{pool}

	var order []string
	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if err := repo.add(ctx, "kept"); err != nil {
			return err
		}
		postgres.AfterCommit(ctx, func(ctx context.Context) error {
			// On the pool, not the transaction: another connection sees the row.
			if postgres.ConnFrom(ctx, nil) != nil {
				t.Error("the context AfterCommit hands out still carries the transaction")
			}
			if n, _ := repo.count(ctx); n != 1 {
				t.Errorf("notes seen after the commit = %d, want 1", n)
			}
			order = append(order, "first")
			return nil
		})
		postgres.AfterCommit(ctx, func(context.Context) error {
			order = append(order, "second")
			return nil
		})
		if len(order) != 0 {
			t.Errorf("ran %v before the commit", order)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Transact() = %v", err)
	}
	if !slices.Equal(order, []string{"first", "second"}) {
		t.Errorf("ran %v, want first then second", order)
	}
}

func TestAfterCommitNeverRunsForARollback(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()

	ran := false
	register := func(ctx context.Context) {
		postgres.AfterCommit(ctx, func(context.Context) error {
			ran = true
			return nil
		})
	}

	_ = postgres.Transact(ctx, pool, func(ctx context.Context) error {
		register(ctx)
		return errors.New("refused")
	})
	if ran {
		t.Error("ran after fn returned an error")
	}

	func() {
		defer func() { _ = recover() }()
		_ = postgres.Transact(ctx, pool, func(ctx context.Context) error {
			register(ctx)
			panic("boom")
		})
	}()
	if ran {
		t.Error("ran after fn panicked")
	}
}

// Work registered inside a savepoint has the fate of its writes: it waits
// for the outermost commit, and goes when the savepoint, or anything around
// it, is rolled back.
func TestAfterCommitInsideASavepoint(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()

	var ran []string
	register := func(ctx context.Context, name string) {
		postgres.AfterCommit(ctx, func(context.Context) error {
			ran = append(ran, name)
			return nil
		})
	}

	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		register(ctx, "outer")
		if err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
			register(ctx, "held")
			return postgres.Transact(ctx, pool, func(ctx context.Context) error {
				register(ctx, "held twice")
				return nil
			})
		}); err != nil {
			return err
		}
		if len(ran) != 0 {
			t.Errorf("ran %v when the savepoint was released, before the commit", ran)
		}
		_ = postgres.Transact(ctx, pool, func(ctx context.Context) error {
			register(ctx, "rolled back")
			return errors.New("the inner step fails")
		})
		return nil
	})
	if err != nil {
		t.Fatalf("Transact() = %v", err)
	}
	if want := []string{"outer", "held", "held twice"}; !slices.Equal(ran, want) {
		t.Errorf("ran %v, want %v", ran, want)
	}

	ran = nil
	_ = postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
			register(ctx, "held")
			return nil
		}); err != nil {
			return err
		}
		return errors.New("the outer step fails")
	})
	if len(ran) != 0 {
		t.Errorf("ran %v, but the transaction around the savepoint rolled back", ran)
	}
}

// A repository method does not know whether its caller opened a
// transaction. Without one its write is already committed.
func TestAfterCommitOutsideATransactionRunsAtOnce(t *testing.T) {
	t.Parallel()

	ran := false
	postgres.AfterCommit(t.Context(), func(context.Context) error {
		ran = true
		return nil
	})
	if !ran {
		t.Error("did not run")
	}
}

// The commit happened: failing work after it must not make the caller
// believe otherwise, or stop the work registered next to it.
//
// Not parallel: it replaces slog's default logger.
func TestAfterCommitFailuresAreLoggedAndDoNotFailTheTransaction(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	pool := pgtest.New(t, notes)
	ctx := t.Context()
	repo := repository{pool}

	ranLast := false
	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if err := repo.add(ctx, "kept"); err != nil {
			return err
		}
		postgres.AfterCommit(ctx, func(context.Context) error { return errors.New("the cache is down") })
		postgres.AfterCommit(ctx, func(context.Context) error { panic("a bug in the hook") })
		postgres.AfterCommit(ctx, func(context.Context) error {
			ranLast = true
			return nil
		})
		return nil
	})
	if err != nil {
		t.Fatalf("Transact() = %v, want nil: the transaction committed", err)
	}
	if n, _ := repo.count(ctx); n != 1 {
		t.Errorf("notes = %d, want the committed 1", n)
	}
	if !ranLast {
		t.Error("the work registered after the failing ones did not run")
	}
	for _, want := range []string{"the cache is down", "a bug in the hook"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log has no line with %q:\n%s", want, logs.String())
		}
	}

	logs.Reset()
	postgres.AfterCommit(ctx, func(context.Context) error { panic("outside a transaction") })
	if !strings.Contains(logs.String(), "outside a transaction") {
		t.Errorf("a panic outside a transaction was not logged:\n%s", logs.String())
	}
}

// Two branches add migrations; the one with the lower version merges last.
// Applying it would give this database an order no fresh one has, so it is
// refused, and the deploy step fails instead of improvising.
func TestMigrateRefusesAMigrationOlderThanTheLastApplied(t *testing.T) {
	t.Parallel()

	const first = "-- +goose Up\nCREATE TABLE a (id int);\n"
	const merged = "-- +goose Up\nCREATE TABLE b (id int);\n"
	const late = "-- +goose Up\nCREATE TABLE c (id int);\n"

	applied := fstest.MapFS{
		"20261128090000_a.sql": {Data: []byte(first)},
		"20261128110000_b.sql": {Data: []byte(merged)},
	}
	pool := pgtest.New(t, applied)
	url := pool.Config().ConnString()

	withLate := fstest.MapFS{
		"20261128090000_a.sql": {Data: []byte(first)},
		"20261128100000_c.sql": {Data: []byte(late)}, // written before b, merged after it
		"20261128110000_b.sql": {Data: []byte(merged)},
	}
	if err := postgres.Migrate(t.Context(), url, withLate, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("Migrate() = nil, want an error for a pending migration older than the last applied")
	}

	var exists bool
	if err := pool.QueryRow(t.Context(), "SELECT to_regclass('c') IS NOT NULL").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("the out-of-order migration was applied")
	}
}
