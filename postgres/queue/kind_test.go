package queue

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// charge is work that must never repeat, in a queue of its own.
type charge struct {
	OrderID int `json:"order_id"`
}

var kindCharge = Kind[charge]{Name: "billing.charge", Queue: "billing", MaxAttempts: 1}

func readQueueAndAttempts(t *testing.T, pool *pgxpool.Pool, id int64) (queue string, maxAttempts int) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), "SELECT queue, max_attempts FROM medusa_jobs WHERE id = $1", id).Scan(&queue, &maxAttempts); err != nil {
		t.Fatalf("read job %d: %v", id, err)
	}
	return queue, maxAttempts
}

// A kind that must never repeat cannot depend on every caller remembering
// MaxAttempts(1). The kind says it once, and an enqueue from a process that
// registers no handlers, like this one, carries it.
func TestAnEnqueueThroughAKindCarriesWhatItDeclares(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	plain := Kind[receipt]{Name: "orders.receipt"}
	patient := Kind[receipt]{Name: "orders.reminder", MaxAttempts: 8}

	tests := []struct {
		name         string
		enqueue      func() (int64, bool, error)
		wantKind     string
		wantQueue    string
		wantAttempts int
	}{
		{"declared", func() (int64, bool, error) { return kindCharge.Enqueue(ctx, c, charge{OrderID: 7}) }, "billing.charge", "billing", 1},
		{"an option overrides the attempts", func() (int64, bool, error) { return kindCharge.Enqueue(ctx, c, charge{}, MaxAttempts(4)) }, "billing.charge", "billing", 4},
		{"an option overrides the queue", func() (int64, bool, error) { return kindCharge.Enqueue(ctx, c, charge{}, In("urgent")) }, "billing.charge", "urgent", 1},
		{"a field left at zero keeps the queue's default", func() (int64, bool, error) { return patient.Enqueue(ctx, c, receipt{}) }, "orders.reminder", DefaultQueue, 8},
		{"nothing declared but the name", func() (int64, bool, error) { return plain.Enqueue(ctx, c, receipt{OrderID: 7}) }, "orders.receipt", DefaultQueue, DefaultMaxAttempts},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, added, err := tt.enqueue()
			if err != nil || !added {
				t.Fatalf("Enqueue() = %v, added %v", err, added)
			}
			var kind string
			if err := pool.QueryRow(ctx, "SELECT kind FROM medusa_jobs WHERE id = $1", id).Scan(&kind); err != nil {
				t.Fatal(err)
			}
			queue, attempts := readQueueAndAttempts(t, pool, id)
			if kind != tt.wantKind || queue != tt.wantQueue || attempts != tt.wantAttempts {
				t.Errorf("a %s job in %q with %d attempts, want %s in %q with %d", kind, queue, attempts, tt.wantKind, tt.wantQueue, tt.wantAttempts)
			}
		})
	}

	for _, wrong := range []Kind[receipt]{{}, {Name: "orders.receipt", MaxAttempts: -1}} {
		if _, _, err := wrong.Enqueue(ctx, c, receipt{}); err == nil {
			t.Errorf("Enqueue() through %+v = nil, want an error", wrong)
		}
	}
}

func TestAKindEnqueuesInsideTheCallersTransaction(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	rolledBack := errors.New("the write around it fails")
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, _, err := kindCharge.EnqueueTx(ctx, c, tx, charge{OrderID: 7}); err != nil {
			return err
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("BeginFunc() = %v", err)
	}

	var jobs int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs").Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 {
		t.Errorf("%d jobs after the rollback, want none", jobs)
	}
}

// The clock enqueues with what the kind declares too.
func TestAPeriodicKindCarriesWhatItDeclares(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	// The worker does not serve the billing queue: the job stays to be read.
	w := fastWorker(c, Queues{DefaultQueue: 1})
	kindCharge.Periodic(w, time.Second, charge{OrderID: 7})
	startWorker(t, w)

	var id int64
	eventually(t, "a slot to be enqueued", func() bool {
		return pool.QueryRow(t.Context(), "SELECT id FROM medusa_jobs WHERE kind = $1 LIMIT 1", kindCharge.Name).Scan(&id) == nil
	})
	if queue, attempts := readQueueAndAttempts(t, pool, id); queue != "billing" || attempts != 1 {
		t.Errorf("job in %q with %d attempts, want billing and 1", queue, attempts)
	}
}

func TestAScheduledKindCarriesWhatItDeclares(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	w := fastWorker(c, Queues{DefaultQueue: 1})
	kindCharge.Schedule(w, "* * * * *", charge{OrderID: 7})
	startWorker(t, w)

	// Every minute: the worker's first tick enqueues the current one.
	var id int64
	eventually(t, "the current minute to be enqueued", func() bool {
		return pool.QueryRow(t.Context(), "SELECT id FROM medusa_jobs WHERE kind = $1 LIMIT 1", kindCharge.Name).Scan(&id) == nil
	})
	if queue, attempts := readQueueAndAttempts(t, pool, id); queue != "billing" || attempts != 1 {
		t.Errorf("job in %q with %d attempts, want billing and 1", queue, attempts)
	}
}

func TestAHandlerRunsUnderTheTimeoutItsKindDeclares(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)

	// The handler reports how its context ended: by the kind's timeout, by
	// the option that replaced it, or not at all within the wait.
	const wait = 500 * time.Millisecond
	ended := make(chan error, 3)
	report := func(ctx context.Context, _ receipt) error {
		select {
		case <-ctx.Done():
			ended <- context.Cause(ctx)
		case <-time.After(wait):
			// The cause and not nil: when both are ready, select picks either.
			ended <- context.Cause(ctx)
		}
		return nil
	}
	next := func() error {
		t.Helper()
		select {
		case err := <-ended:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for the handler")
			return nil
		}
	}

	declared := Kind[receipt]{Name: "export.declared", Timeout: 50 * time.Millisecond}
	removed := Kind[receipt]{Name: "export.removed", Timeout: 50 * time.Millisecond}
	none := Kind[receipt]{Name: "export.none"}

	w := fastWorker(c, Queues{DefaultQueue: 3})
	declared.Register(w, report)
	removed.Register(w, report, Timeout(0))
	none.Register(w, report)
	startWorker(t, w)

	if _, _, err := declared.Enqueue(t.Context(), c, receipt{}); err != nil {
		t.Fatal(err)
	}
	if err := next(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the handler's context ended with %v, want the kind's timeout", err)
	}

	for _, kind := range []Kind[receipt]{removed, none} {
		if _, _, err := kind.Enqueue(t.Context(), c, receipt{}); err != nil {
			t.Fatal(err)
		}
		if err := next(); err != nil {
			t.Errorf("the handler of %s had its context ended with %v, want no timeout", kind.Name, err)
		}
	}
}

// A handler that fences its side effects needs the job, and still gets the
// payload decoded and the kind's timeout.
func TestAKindsHandlerCanTakeTheJob(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	kind := Kind[receipt]{Name: "orders.render", Timeout: time.Minute}
	type seen struct {
		order    int
		token    string
		held     bool
		deadline bool
	}
	handled := make(chan seen, 1)

	w := fastWorker(c, Queues{DefaultQueue: 1})
	kind.Handle(w, func(ctx context.Context, job *Job, payload receipt) error {
		held, err := c.HoldsLease(ctx, job)
		if err != nil {
			return err
		}
		_, deadline := ctx.Deadline()
		handled <- seen{order: payload.OrderID, token: job.LeaseToken, held: held, deadline: deadline}
		return nil
	})
	startWorker(t, w)

	id, _, err := kind.Enqueue(t.Context(), c, receipt{OrderID: 7})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-handled:
		if got.order != 7 || got.token == "" || !got.held || !got.deadline {
			t.Errorf("the handler saw %+v, want order 7, a lease it holds and the kind's deadline", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the handler")
	}

	// A payload of another shape is not retried: no attempt can decode it.
	if _, err := pool.Exec(t.Context(), "UPDATE medusa_jobs SET status = 'queued', attempts = 0, payload = '\"not a receipt\"' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the job with a payload that does not decode to fail", func() bool {
		row := readJob(t, pool, id)
		return row.status == "failed" && row.attempts == 1
	})
}

// A kind declared wrong stops the worker's process where it is wired, not
// at its first job.
func TestAKindDeclaredWrongPanicsWhenItIsWired(t *testing.T) {
	t.Parallel()
	c := New(nil)

	handler := func(context.Context, receipt) error { return nil }
	tests := []struct {
		name string
		kind Kind[receipt]
	}{
		{"no name", Kind[receipt]{}},
		{"negative attempts", Kind[receipt]{Name: "orders.receipt", MaxAttempts: -1}},
		{"negative timeout", Kind[receipt]{Name: "orders.receipt", Timeout: -time.Second}},
		{"a concurrency without a key", Kind[receipt]{Name: "orders.receipt", Concurrency: Concurrency{Limit: 2}}},
		{"a concurrency that allows no job", Kind[receipt]{Name: "orders.receipt", Concurrency: Concurrency{Key: "mail"}}},
	}
	wirings := map[string]func(Kind[receipt], *Worker){
		"Register": func(k Kind[receipt], w *Worker) { k.Register(w, handler) },
		"Handle": func(k Kind[receipt], w *Worker) {
			k.Handle(w, func(context.Context, *Job, receipt) error { return nil })
		},
		"Schedule": func(k Kind[receipt], w *Worker) { k.Schedule(w, "* * * * *", receipt{}) },
		"Periodic": func(k Kind[receipt], w *Worker) { k.Periodic(w, time.Minute, receipt{}) },
	}
	for _, tt := range tests {
		for name, wire := range wirings {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				defer func() {
					if recover() == nil {
						t.Errorf("%s of %+v did not panic", name, tt.kind)
					}
				}()
				wire(tt.kind, fastWorker(c, Queues{DefaultQueue: 1}))
			})
		}
	}
}
