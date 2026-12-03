package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/imlargo/medusa/postgres"
)

// Kind declares one kind of job, once: its name, the type of its payload, and
// how its jobs run. Declare it as a package variable next to the payload
// type and the handler, and enqueue, register and schedule through it:
//
//	// An export bills the customer: a run that failed is not tried again.
//	var KindExport = queue.Kind[ExportJob]{
//	    Name:        "report.export",
//	    MaxAttempts: 1,
//	    Timeout:     10 * time.Minute,
//	}
//
//	// where the cause is written, in its transaction
//	_, _, err := report.KindExport.EnqueueTx(ctx, jobs, tx, report.ExportJob{ReportID: id})
//
//	// in the worker
//	report.KindExport.Register(worker, exports.Run)
//
// Every enqueue made through the kind carries its attempts and its queue,
// from any process, whether or not it registers handlers. A payload of
// another type does not compile. The functions that take a kind as a string
// ([Client.Enqueue], [Register], [Worker.Handle], [Worker.Schedule]) know
// nothing of what is declared here: a kind declared as a Kind is used
// through it everywhere, and declared in one place, since two Kinds of the
// same name are two declarations.
//
// A zero field leaves the queue's own default. Changing a field changes the
// jobs enqueued from then on; those already waiting keep the queue and the
// attempts they were enqueued with, while a new Timeout holds for every run
// that starts after the deploy.
type Kind[T any] struct {
	// Name identifies the kind, as "<feature>.<job>": "report.export". It is
	// stored with every job, so renaming it orphans the jobs that wait.
	Name string

	// Queue is the queue the jobs go to, [DefaultQueue] when empty. A worker
	// has to serve it, or the jobs wait forever. The option In overrides it
	// for one enqueue.
	Queue string

	// MaxAttempts is how many times a job runs before it is failed,
	// [DefaultMaxAttempts] when zero. Use 1 for work that must not be
	// tried again: the job is failed after its first run fails, or after
	// its worker dies in the middle of it. That is not "at most once": a
	// run interrupted by a worker shutting down gets its attempt back and
	// starts over, and so does a failed job someone puts back with Retry.
	// The option MaxAttempts overrides it for one enqueue.
	MaxAttempts int

	// Timeout cancels the handler's context after this long, and the run
	// counts as a failed attempt. Zero means no timeout. The handler option
	// Timeout overrides it.
	Timeout time.Duration

	// Concurrency limits how many jobs run at once among those that share
	// its key, whatever their kind: several kinds that call one provider
	// declare the same value. The zero value is no limit. The option
	// [ConcurrencyKey] overrides it for one enqueue, which is how a kind
	// is limited by a key from its payload, such as the tenant.
	Concurrency Concurrency
}

// Enqueue adds a job of the kind outside a transaction. See [Kind.EnqueueTx].
func (k Kind[T]) Enqueue(ctx context.Context, jobs *Client, payload T, opts ...EnqueueOption) (int64, bool, error) {
	return jobs.Enqueue(ctx, k.Name, payload, k.withDeclared(opts)...)
}

// EnqueueTx adds a job of the kind with payload through tx, as
// [Client.EnqueueTx] does, in the kind's queue and with its attempts unless
// opts say otherwise.
func (k Kind[T]) EnqueueTx(ctx context.Context, jobs *Client, tx postgres.Conn, payload T, opts ...EnqueueOption) (int64, bool, error) {
	return jobs.EnqueueTx(ctx, tx, k.Name, payload, k.withDeclared(opts)...)
}

// Register registers fn as the handler of the kind on w, as [Register] does,
// under the kind's timeout unless opts set another. It panics on a kind
// that is declared wrong (no name, negative attempts or timeout) or
// registered twice, wiring mistakes found when the worker is built.
func (k Kind[T]) Register(w *Worker, fn func(ctx context.Context, payload T) error, opts ...HandlerOption) {
	k.Handle(w, func(ctx context.Context, _ *Job, payload T) error { return fn(ctx, payload) }, opts...)
}

// Handle is Register for a handler that also needs the job itself: its
// LeaseToken to fence a side effect, the job to ask [Client.HoldsLease]
// about, its Attempt. A payload that does not decode into T fails the job
// permanently.
func (k Kind[T]) Handle(w *Worker, fn func(ctx context.Context, job *Job, payload T) error, opts ...HandlerOption) {
	k.mustBeValid()
	if k.Timeout > 0 {
		opts = append([]HandlerOption{Timeout(k.Timeout)}, opts...)
	}
	w.Handle(k.Name, func(ctx context.Context, job *Job) error {
		var payload T
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			return Permanent(fmt.Errorf("decode payload: %w", err))
		}
		return fn(ctx, job, payload)
	}, opts...)
}

// Schedule enqueues a job of the kind with payload at the minutes a cron
// expression names, as [Worker.Schedule] does.
func (k Kind[T]) Schedule(w *Worker, cronExpr string, payload T, opts ...EnqueueOption) {
	k.mustBeValid()
	w.Schedule(k.Name, cronExpr, payload, k.withDeclared(opts)...)
}

// Periodic enqueues a job of the kind with payload once per interval, as
// [Worker.Periodic] does.
func (k Kind[T]) Periodic(w *Worker, every time.Duration, payload T, opts ...EnqueueOption) {
	k.mustBeValid()
	w.Periodic(k.Name, every, payload, k.withDeclared(opts)...)
}

// withDeclared puts what the kind declares before opts, so that an option
// of the same name overrides it.
func (k Kind[T]) withDeclared(opts []EnqueueOption) []EnqueueOption {
	declared := make([]EnqueueOption, 0, 3+len(opts))
	if k.Queue != "" {
		declared = append(declared, In(k.Queue))
	}
	if k.MaxAttempts != 0 {
		declared = append(declared, MaxAttempts(k.MaxAttempts))
	}
	if k.Concurrency != (Concurrency{}) {
		declared = append(declared, ConcurrencyKey(k.Concurrency.Key, k.Concurrency.Limit))
	}
	return append(declared, opts...)
}

// mustBeValid panics on a declaration no job could be enqueued or run with.
// The functions that wire a worker check it, so the mistake stops that
// process when it starts. A process that only enqueues gets it as the error
// of its first enqueue.
func (k Kind[T]) mustBeValid() {
	switch {
	case k.Name == "":
		panic("queue: a Kind has no name")
	case k.MaxAttempts < 0:
		panic("queue: the kind " + k.Name + " declares negative attempts")
	case k.Timeout < 0:
		panic("queue: the kind " + k.Name + " declares a negative timeout")
	case k.Concurrency != (Concurrency{}) && (k.Concurrency.Key == "" || k.Concurrency.Limit < 1):
		panic("queue: the kind " + k.Name + " declares a concurrency without a key, or that allows no job")
	}
}
