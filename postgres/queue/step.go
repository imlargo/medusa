package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/imlargo/medusa/postgres"
)

// ErrStepOutsideJob is returned by [Step] and [StepValue] when ctx is not
// the context of a job's handler: there is no job to record the step on.
// The handler's context was replaced on the way, or the function was called
// from a request.
var ErrStepOutsideJob = errors.New("queue: a step runs in the context of a job's handler")

// maxStepValue is the largest value a step may store, in bytes of JSON.
const maxStepValue = 64 << 10

// steps is what a run knows of the steps of its job. It travels in the
// handler's context.
type steps struct {
	client *Client
	job    *Job

	mu sync.Mutex
	// done holds the value of each step that finished, by name: read at the
	// claim, and added to as this run finishes more.
	done map[string]json.RawMessage
}

type stepsKey struct{}

func withSteps(ctx context.Context, client *Client, job *Job) context.Context {
	done := job.steps
	if done == nil {
		done = make(map[string]json.RawMessage)
	}
	return context.WithValue(ctx, stepsKey{}, &steps{client: client, job: job, done: done})
}

// Step runs fn once per job. A handler that does its work in steps does not
// repeat the ones that finished when the job runs again, after a failure,
// a deploy that stopped the worker, or a worker that died:
//
//	func render(ctx context.Context, job RenderJob) error {
//	    if err := queue.Step(ctx, "download", func(ctx context.Context) error { ... }); err != nil {
//	        return err
//	    }
//	    return queue.Step(ctx, "encode", func(ctx context.Context) error { ... })
//	}
//
// A step that returned nil is recorded on the job, and every later call
// with its name, in this run or another, returns nil without calling fn. A
// step that returned an error is not recorded: Step returns the error, and
// the step runs again with the job. A step that finished is recorded even
// when the run was told to stop while it worked, by a deploy or by the
// handler's timeout; the next step is then not started, and Step returns
// why the run ended.
//
// The record is written under the job's lease. Step asks before it calls
// fn, and a run that lost the job to another worker cannot record a step:
// Step then returns an error that wraps [ErrLeaseLost], whatever fn
// returned, and the handler returns it.
//
// fn can still run twice: when the worker dies after fn returned and before
// the record was written, and when a run that lost its lease is still inside
// fn while the next one starts it. So fn is safe to repeat, as a handler is;
// what Step removes is repeating the work that is known to be done.
//
// A step whose work is a write to the queue's own database can be made
// one thing with its record: call Step inside postgres.Transact, with its
// ctx, and the record is committed with what fn wrote, or not at all. Such
// a step holds the job's row from before fn until the commit, and the
// renewals of the lease wait behind it, so it is for one short write: one
// step in the transaction, called before any other write of it, and
// nothing slow in fn or after it. A transaction that lasts a third of the
// lease costs the run its job. Until it commits the step is not done: a
// second call with its name in the same transaction runs fn again.
//
// name is unique in the handler, and stable: it is how the next run finds
// the step. Renaming a step in a deploy runs it again for the jobs that
// had finished it. A handler can name a step after an item of its work
// ("page-3") when the items are few: the steps of a job are tens, read
// with it at every claim, not thousands. Steps with different names can
// run in several goroutines of one handler; two calls with one name at the
// same time both run fn.
//
// The steps belong to one job: they say what that job did, not what is
// true now. A handler whose work is "whatever is pending" (a purge, a
// sync) and that is registered with [Coalesce] gains little from them.
// A subscriber of an event is a handler, and can use steps too.
//
// Steps run in the order the handler calls them; Step does not order them,
// run them in parallel or wait between them. [Client.Retry] keeps a failed
// job's steps, so the retried job continues where it stopped;
// [Client.RetryFromStart] forgets them.
func Step(ctx context.Context, name string, fn func(ctx context.Context) error) error {
	_, err := runStep(ctx, name, false, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, fn(ctx)
	})
	return err
}

// StepValue is [Step] for a step that makes something a later step needs:
// the value fn returned is stored with the job, as JSON, and returned again
// by every later call with that name, without calling fn.
//
//	upload, err := queue.StepValue(ctx, "upload", func(ctx context.Context) (Upload, error) { ... })
//	if err != nil {
//	    return err
//	}
//	return queue.Step(ctx, "publish", func(ctx context.Context) error { return publish(ctx, upload.Key) })
//
// What StepValue returns is always what JSON kept of the value, in the run
// that made it too: a field JSON does not carry is empty from the start,
// not only after a retry. The value is at most 64 KiB, since it lives in
// the job's row: store the key of what the step made, not the thing. A
// larger one fails the step with a [Permanent] error, as a retry would make
// it again.
//
// Changing T in a deploy changes what the jobs already in the queue decode
// to. A field that was added is empty for them. A stored value that no
// longer decodes into T counts as a step that did not finish: fn runs
// again. So add fields, and rename the step when its value changes shape.
func StepValue[T any](ctx context.Context, name string, fn func(ctx context.Context) (T, error)) (T, error) {
	return runStep(ctx, name, true, fn)
}

// runStep is Step and StepValue. keep says the caller wants the value.
func runStep[T any](ctx context.Context, name string, keep bool, fn func(ctx context.Context) (T, error)) (T, error) {
	var zero T

	run, ok := ctx.Value(stepsKey{}).(*steps)
	if !ok {
		return zero, ErrStepOutsideJob
	}
	if name == "" {
		return zero, Permanent(errors.New("queue: a step needs a name"))
	}

	if stored, done := run.value(name); done {
		if !keep {
			return zero, nil
		}
		var value T
		if err := json.Unmarshal(stored, &value); err == nil {
			return value, nil
		}
		// What an earlier build stored is not a T: the step runs again.
	}

	// A run that was told to stop does not start another step.
	if ctx.Err() != nil {
		return zero, context.Cause(ctx)
	}
	// Asked before the work, not only after it. Inside a transaction this
	// also takes the job's row first and the step's own rows second, the
	// order Cancel and HoldsLease take them in.
	held, err := run.client.holdsJob(ctx, run.job)
	if err != nil {
		return zero, err
	}
	if !held {
		return zero, fmt.Errorf("queue: step %q of job %d was not started: %w", name, run.job.ID, ErrLeaseLost)
	}

	value, err := fn(ctx)
	if err != nil {
		return zero, err
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return zero, Permanent(fmt.Errorf("queue: store the value of step %q of job %d: %w", name, run.job.ID, err))
	}
	if len(encoded) > maxStepValue {
		return zero, Permanent(fmt.Errorf("queue: the value of step %q of job %d is %d bytes, over the %d a step may store", name, run.job.ID, len(encoded), maxStepValue))
	}
	// Every run gets the value as JSON kept it, the first one too.
	var kept T
	if keep {
		if err := json.Unmarshal(encoded, &kept); err != nil {
			return zero, Permanent(fmt.Errorf("queue: the value of step %q of job %d does not survive JSON: %w", name, run.job.ID, err))
		}
	}

	// The work is done: it is recorded even if the run was told to stop
	// meanwhile. The lease still decides whether this run may.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	owned, err := run.client.recordStep(recordCtx, run.job, name, encoded)
	if err != nil {
		return zero, err
	}
	if !owned {
		return zero, fmt.Errorf("queue: step %q of job %d was not recorded: %w", name, run.job.ID, ErrLeaseLost)
	}
	// Known to this run once the record is committed: a transaction that
	// rolls back takes the record with it, and the step is not done.
	postgres.AfterCommit(ctx, func(context.Context) error {
		run.finish(name, encoded)
		return nil
	})

	if cause := context.Cause(ctx); cause != nil {
		return zero, cause
	}
	return kept, nil
}

func (s *steps) value(name string) (json.RawMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, done := s.done[name]
	return stored, done
}

func (s *steps) finish(name string, value json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done[name] = value
}

// holdsJob reports whether this run still holds the job, and keeps the
// answer true for as long as the transaction of ctx lasts, when there is
// one.
func (c *Client) holdsJob(ctx context.Context, job *Job) (bool, error) {
	var held bool
	err := postgres.ConnFrom(ctx, c.conn).QueryRow(ctx, `
		SELECT true FROM medusa_jobs
		WHERE id = $1 AND lease_token = $2::uuid AND status = 'running'
		FOR SHARE`, job.ID, job.LeaseToken).Scan(&held)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("queue: check the lease of job %d: %w", job.ID, err)
	}
	return held, nil
}

// recordStep marks a step of job as finished, with its value, and reports
// whether this run still holds the job. It runs on the transaction of ctx
// when there is one, so a step called inside one is recorded with it.
func (c *Client) recordStep(ctx context.Context, job *Job, name string, value json.RawMessage) (bool, error) {
	tag, err := postgres.ConnFrom(ctx, c.conn).Exec(ctx, `
		UPDATE medusa_jobs
		SET steps = steps || jsonb_build_object($3::text, $4::jsonb)
		WHERE id = $1 AND lease_token = $2::uuid AND status = 'running'`,
		job.ID, job.LeaseToken, name, string(value))
	if err != nil {
		return false, fmt.Errorf("queue: record step %q of job %d: %w", name, job.ID, err)
	}
	return tag.RowsAffected() == 1, nil
}
