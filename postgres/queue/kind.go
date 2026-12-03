package queue

import (
	"context"
	"time"

	"github.com/imlargo/medusa/postgres"
)

// Kind declares one kind of job, once: its name, the type of its payload, and
// how its jobs run. Declare it as a package variable next to the payload
// type and the handler, and enqueue, register and schedule through it:
//
//	// An export bills the customer: it runs once, and fails rather than repeat.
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
// ([Client.Enqueue], [Register], [Worker.Schedule]) know nothing of what is
// declared here: a kind declared as a Kind is used through it everywhere.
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
	// [DefaultMaxAttempts] when zero. Use 1 for work that must never
	// repeat: the job then fails, instead of running again, even when its
	// worker dies in the middle of it. The option MaxAttempts overrides it
	// for one enqueue.
	MaxAttempts int

	// Timeout cancels the handler's context after this long, and the run
	// counts as a failed attempt. Zero means no timeout. The handler option
	// Timeout overrides it.
	Timeout time.Duration
}

// Enqueue adds a job of the kind outside a transaction. See [Kind.EnqueueTx].
func (k Kind[T]) Enqueue(ctx context.Context, jobs *Client, payload T, opts ...EnqueueOption) (int64, bool, error) {
	return jobs.Enqueue(ctx, k.Name, payload, k.enqueueOptions(opts)...)
}

// EnqueueTx adds a job of the kind with payload through tx, as
// [Client.EnqueueTx] does, in the kind's queue and with its attempts unless
// opts say otherwise.
func (k Kind[T]) EnqueueTx(ctx context.Context, jobs *Client, tx postgres.Conn, payload T, opts ...EnqueueOption) (int64, bool, error) {
	return jobs.EnqueueTx(ctx, tx, k.Name, payload, k.enqueueOptions(opts)...)
}

// Register registers fn as the handler of the kind on w, as [Register] does,
// under the kind's timeout unless opts set another. It panics on a kind that
// is declared wrong (no name, negative attempts or timeout) or registered
// twice, wiring mistakes found at startup.
func (k Kind[T]) Register(w *Worker, fn func(ctx context.Context, payload T) error, opts ...HandlerOption) {
	k.mustBeValid()
	if k.Timeout > 0 {
		opts = append([]HandlerOption{Timeout(k.Timeout)}, opts...)
	}
	Register(w, k.Name, fn, opts...)
}

// Schedule enqueues a job of the kind with payload at the minutes a cron
// expression names, as [Worker.Schedule] does.
func (k Kind[T]) Schedule(w *Worker, cronExpr string, payload T, opts ...EnqueueOption) {
	k.mustBeValid()
	w.Schedule(k.Name, cronExpr, payload, k.enqueueOptions(opts)...)
}

// Periodic enqueues a job of the kind with payload once per interval, as
// [Worker.Periodic] does.
func (k Kind[T]) Periodic(w *Worker, every time.Duration, payload T, opts ...EnqueueOption) {
	k.mustBeValid()
	w.Periodic(k.Name, every, payload, k.enqueueOptions(opts)...)
}

// enqueueOptions puts what the kind declares before opts, so that an option
// of the same name overrides it.
func (k Kind[T]) enqueueOptions(opts []EnqueueOption) []EnqueueOption {
	declared := make([]EnqueueOption, 0, 2+len(opts))
	if k.Queue != "" {
		declared = append(declared, In(k.Queue))
	}
	if k.MaxAttempts != 0 {
		declared = append(declared, MaxAttempts(k.MaxAttempts))
	}
	return append(declared, opts...)
}

// mustBeValid panics on a declaration no job could be enqueued or run with.
// The functions called at startup check it, so the mistake stops the
// process there and not at the first enqueue.
func (k Kind[T]) mustBeValid() {
	switch {
	case k.Name == "":
		panic("queue: a Kind has no name")
	case k.MaxAttempts < 0:
		panic("queue: the kind " + k.Name + " declares negative attempts")
	case k.Timeout < 0:
		panic("queue: the kind " + k.Name + " declares a negative timeout")
	}
}
