package queuetest_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/postgres/queue/queuetest"
)

var noMigrations = fstest.MapFS{"00001_init.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}

type receipt struct {
	OrderID int `json:"order_id"`
}

const kindReceipt = "orders.receipt"

func setup(t *testing.T) (*queue.Client, *pgxpool.Pool) {
	t.Helper()
	pool := pgtest.New(t, noMigrations)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the queue: %v", err)
	}
	return queue.New(pool), pool
}

func TestEnqueuedReturnsThePayloadsOfTheWaitingJobsOfAKind(t *testing.T) {
	t.Parallel()
	jobs, pool := setup(t)
	ctx := t.Context()

	if got := queuetest.Enqueued[receipt](t, pool, kindReceipt); len(got) != 0 {
		t.Errorf("Enqueued() on an empty queue = %v, want nothing", got)
	}

	for _, order := range []int{1, 2} {
		if _, _, err := jobs.Enqueue(ctx, kindReceipt, receipt{OrderID: order}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := jobs.Enqueue(ctx, "orders.other", receipt{OrderID: 3}); err != nil {
		t.Fatal(err)
	}
	// Not due for an hour, and still enqueued.
	if _, _, err := jobs.Enqueue(ctx, kindReceipt, receipt{OrderID: 4}, queue.After(time.Hour)); err != nil {
		t.Fatal(err)
	}

	want := []receipt{{OrderID: 1}, {OrderID: 2}, {OrderID: 4}}
	if got := queuetest.Enqueued[receipt](t, pool, kindReceipt); !slices.Equal(got, want) {
		t.Errorf("Enqueued() = %v, want %v", got, want)
	}

	// What a transaction enqueued is seen through it, and gone with it.
	rolledBack := errors.New("rolled back")
	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		tx := postgres.ConnFrom(ctx, pool)
		if _, _, err := jobs.EnqueueTx(ctx, tx, kindReceipt, receipt{OrderID: 5}); err != nil {
			return err
		}
		if got := queuetest.Enqueued[receipt](t, tx, kindReceipt); len(got) != 4 {
			t.Errorf("Enqueued() inside the transaction = %v, want the 4 jobs", got)
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("Transact() = %v", err)
	}
	if got := queuetest.Enqueued[receipt](t, pool, kindReceipt); len(got) != 3 {
		t.Errorf("Enqueued() after the rollback = %v, want the 3 jobs", got)
	}
}

func TestRunNextRunsOneJobThroughItsHandlerAndRecordsTheOutcome(t *testing.T) {
	t.Parallel()
	jobs, pool := setup(t)
	ctx := t.Context()

	type contextKey struct{}
	var (
		handled []int
		fail    error
		gaveUp  int
	)
	worker := jobs.Worker(nil, queue.Queues{queue.DefaultQueue: 1},
		queue.WithJobContext(func(ctx context.Context, job *queue.Job) context.Context {
			return context.WithValue(ctx, contextKey{}, job.Kind)
		}),
		queue.WithOnGiveUp(func(context.Context, *queue.Job, error) error {
			gaveUp++
			return nil
		}),
	)
	queue.Register(worker, kindReceipt, func(ctx context.Context, r receipt) error {
		if ctx.Value(contextKey{}) != kindReceipt {
			t.Error("the handler did not get the context the worker prepares")
		}
		handled = append(handled, r.OrderID)
		return fail
	})

	// The second is in a queue the worker does not serve and due in an hour:
	// a test runs it all the same.
	if _, _, err := jobs.Enqueue(ctx, kindReceipt, receipt{OrderID: 1}); err != nil {
		t.Fatal(err)
	}
	id, _, err := jobs.Enqueue(ctx, kindReceipt, receipt{OrderID: 2}, queue.In("mail"), queue.After(time.Hour), queue.MaxAttempts(2))
	if err != nil {
		t.Fatal(err)
	}

	if err := queuetest.RunNext(t, worker, kindReceipt); err != nil {
		t.Fatalf("RunNext() = %v", err)
	}
	if !slices.Equal(handled, []int{1}) {
		t.Fatalf("handled orders %v, want the first only", handled)
	}
	if got := queuetest.Enqueued[receipt](t, pool, kindReceipt); !slices.Equal(got, []receipt{{OrderID: 2}}) {
		t.Errorf("Enqueued() after one run = %v, want the second job only", got)
	}

	// A failed run waits for its retry, which the next call runs without
	// waiting. Out of attempts, the job is failed and the application told.
	fail = errors.New("the mail server is down")
	for attempt := 1; attempt <= 2; attempt++ {
		if err := queuetest.RunNext(t, worker, kindReceipt); !errors.Is(err, fail) {
			t.Fatalf("RunNext() on attempt %d = %v, want the handler's error", attempt, err)
		}
	}
	statuses, err := jobs.Status(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := statuses[id]; got.State != queue.StateFailed || got.Attempts != 2 {
		t.Errorf("the job is %s after %d attempts, want failed after 2", got.State, got.Attempts)
	}
	if gaveUp != 1 {
		t.Errorf("the give-up hook ran %d times, want 1", gaveUp)
	}
}

// fatal records that a helper failed the test, in place of failing this one.
type fatal struct {
	testing.TB
	message string
}

func (f *fatal) Fatalf(format string, args ...any) {
	f.message = format
	panic(f)
}

// failsTheTest runs fn with a testing.TB whose Fatalf is caught, and reports
// whether fn called it.
func failsTheTest(t *testing.T, fn func(t testing.TB)) (failed bool) {
	t.Helper()
	recorder := &fatal{TB: t}
	defer func() {
		if recovered := recover(); recovered != nil {
			if recovered != any(recorder) {
				panic(recovered)
			}
			failed = true
		}
	}()
	fn(recorder)
	return false
}

func TestRunNextFailsTheTestWhenThereIsNothingToRun(t *testing.T) {
	t.Parallel()
	jobs, _ := setup(t)

	worker := jobs.Worker(nil, queue.Queues{queue.DefaultQueue: 1})
	queue.Register(worker, kindReceipt, func(context.Context, receipt) error { return nil })

	if !failsTheTest(t, func(t testing.TB) { _ = queuetest.RunNext(t, worker, kindReceipt) }) {
		t.Error("RunNext() with no job waiting did not fail the test")
	}
	if !failsTheTest(t, func(t testing.TB) { _ = queuetest.RunNext(t, worker, "orders.unregistered") }) {
		t.Error("RunNext() for a kind with no handler did not fail the test")
	}
}

func TestEnqueuedFailsTheTestOnAPayloadOfAnotherShape(t *testing.T) {
	t.Parallel()
	jobs, pool := setup(t)

	if _, _, err := jobs.Enqueue(t.Context(), kindReceipt, "not an object"); err != nil {
		t.Fatal(err)
	}
	if !failsTheTest(t, func(t testing.TB) { _ = queuetest.Enqueued[receipt](t, pool, kindReceipt) }) {
		t.Error("Enqueued() did not fail the test on a payload that does not decode")
	}
}
