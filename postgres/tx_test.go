package postgres_test

import (
	"bytes"
	"context"
	"errors"
	"log"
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

// A transaction whose commit fails did not happen, even though fn returned
// nil: here a statement failed and its error was dropped.
func TestAfterCommitNeverRunsWhenTheCommitFails(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)

	ran := false
	err := postgres.Transact(t.Context(), pool, func(ctx context.Context) error {
		postgres.AfterCommit(ctx, func(context.Context) error {
			ran = true
			return nil
		})
		_, _ = postgres.ConnFrom(ctx, pool).Exec(ctx, "SELECT 1/0")
		return nil
	})
	if err == nil {
		t.Fatal("Transact() = nil, want the error of a commit that rolled back")
	}
	if ran {
		t.Error("ran for a transaction that did not commit")
	}
}

type contextKey struct{}

// The caller may be gone by the time the commit returns. The write is not,
// so the work after it still gets a context it can use, with the caller's
// values.
func TestAfterCommitIsNotCanceledWithTheCaller(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), contextKey{}, "request-1"))
	defer cancel()

	ran := false
	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		postgres.AfterCommit(ctx, func(context.Context) error {
			cancel() // the caller goes away between the commit and the next function
			return nil
		})
		postgres.AfterCommit(ctx, func(ctx context.Context) error {
			ran = true
			if err := ctx.Err(); err != nil {
				t.Errorf("the context after the commit is done: %v", err)
			}
			if ctx.Value(contextKey{}) != "request-1" {
				t.Error("the context after the commit lost the caller's values")
			}
			return nil
		})
		return nil
	})
	if err != nil {
		t.Fatalf("Transact() = %v", err)
	}
	if !ran {
		t.Error("the second function did not run")
	}
}

// A closure easily keeps the transaction's context past the transaction.
// Work registered with it is not lost in silence: it follows what happened
// to that transaction.
func TestAfterCommitWithAContextKeptPastItsTransaction(t *testing.T) {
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

	var committed context.Context
	if err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		committed = ctx
		postgres.AfterCommit(ctx, func(context.Context) error {
			register(ctx, "from a function that kept the transaction's context")
			return nil
		})
		return nil
	}); err != nil {
		t.Fatalf("Transact() = %v", err)
	}
	register(committed, "after a commit")

	var rolledBack context.Context
	_ = postgres.Transact(ctx, pool, func(ctx context.Context) error {
		rolledBack = ctx
		return errors.New("refused")
	})
	register(rolledBack, "after a rollback")

	// A savepoint that was released, inside a transaction that then fails.
	_ = postgres.Transact(ctx, pool, func(ctx context.Context) error {
		var released context.Context
		if err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
			released = ctx
			return nil
		}); err != nil {
			return err
		}
		register(released, "after a savepoint whose transaction rolled back")
		return errors.New("refused")
	})

	want := []string{"from a function that kept the transaction's context", "after a commit"}
	if !slices.Equal(ran, want) {
		t.Errorf("ran %v, want %v", ran, want)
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
	previous, output, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() {
		// SetDefault also pointed the log package at the new handler, and
		// setting the first default back does not undo that.
		slog.SetDefault(previous)
		log.SetOutput(output)
		log.SetFlags(flags)
	})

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
