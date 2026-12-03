// Package queuetest is for tests of code that enqueues jobs or handles them:
// it reads what was enqueued and runs a job when the test says so, with no
// worker polling in the background and nothing to wait for.
//
//	func TestCheckoutSendsAReceipt(t *testing.T) {
//	    pool := pgtest.New(t, migrations.FS)
//	    if err := queue.Install(t.Context(), pool); err != nil {
//	        t.Fatal(err)
//	    }
//	    jobs := queue.New(pool)
//	    outbox := &mailtest.Sender{}
//	    worker := jobs.Worker(nil, queue.Queues{queue.DefaultQueue: 1})
//	    orders.KindReceipt.Register(worker, orders.SendReceipt(outbox))
//
//	    // ...the write under test, which enqueues the job...
//
//	    if got := queuetest.Enqueued[orders.ReceiptJob](t, pool, orders.KindReceipt.Name); len(got) != 1 {
//	        t.Fatalf("enqueued %d receipts, want 1", len(got))
//	    }
//	    if err := queuetest.RunNext(t, worker, orders.KindReceipt.Name); err != nil {
//	        t.Fatalf("the receipt job failed: %v", err)
//	    }
//	    // ...assert on outbox...
//	}
//
// The worker is never started: RunNext runs each job in the test's own
// goroutine.
package queuetest

import (
	"encoding/json"
	"testing"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/postgres/queue/internal/bridge"
)

// Enqueued returns the payloads of the jobs of kind that are waiting to run,
// decoded into T, in the order a worker would take them. A job that already
// ran is not among them, whatever its outcome, unless it is waiting for a
// retry. It fails the test on a payload that does not decode into T.
//
// Call it with the pool after the code under test returned, or with the
// transaction's connection to see what an open transaction has enqueued.
func Enqueued[T any](t testing.TB, conn postgres.Conn, kind string) []T {
	t.Helper()

	rows, err := conn.Query(t.Context(), `
		SELECT payload FROM medusa_jobs
		WHERE kind = $1 AND status = 'queued'
		ORDER BY priority DESC, scheduled_for, id`, kind)
	if err != nil {
		t.Fatalf("queuetest: read the %s jobs: %v", kind, err)
	}
	defer rows.Close()

	var payloads []T
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("queuetest: read the %s jobs: %v", kind, err)
		}
		var payload T
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("queuetest: the payload of a %s job does not decode into %T: %v\n%s", kind, payload, err, raw)
		}
		payloads = append(payloads, payload)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("queuetest: read the %s jobs: %v", kind, err)
	}
	return payloads
}

// RunNext runs the next waiting job of kind through the handler registered
// on worker, in the calling goroutine, and returns the handler's error. A
// panic of the handler comes back as a *[queue.PanicError].
//
// The job runs as a started worker would run it: with the context the
// worker's WithJobContext prepares, under the handler's options, and with
// its outcome recorded. After an error the job waits for its retry, or is
// failed when it has no attempts left or the error is permanent, and the
// worker's hooks are called. Two things differ, because a test should not
// wait: the job runs whether or not it is due yet, so one enqueued with
// queue.After, or waiting for a retry, runs now, and it is taken from
// whatever queue it is in, also one the worker does not serve.
//
// It fails the test when no job of kind is waiting, or when the worker has
// no handler for kind. Do not start the worker as well: it would race the
// test for the jobs.
func RunNext(t testing.TB, worker *queue.Worker, kind string) error {
	t.Helper()

	run, err := bridge.RunNext(t.Context(), worker, kind)
	if err != nil {
		t.Fatalf("queuetest: run the next %s job: %v", kind, err)
	}
	if !run.Ran {
		t.Fatalf("queuetest: no %s job is waiting to run", kind)
	}
	return run.HandlerErr
}
