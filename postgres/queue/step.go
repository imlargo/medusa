package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/imlargo/medusa/postgres"
)

// ErrStepOutsideJob is returned by [Step] and [StepValue] when ctx is not
// the context of a job's handler: there is no job to record the step on.
// The handler's context was replaced on the way, or the function was called
// from a request.
var ErrStepOutsideJob = errors.New("queue: a step runs in the context of a job's handler")

// MaxStepValue is the largest value a step may store, in bytes of JSON. A
// step's value lives in the job's row and is read at every claim: store the
// key of what the step made, not the thing itself.
const MaxStepValue = 64 << 10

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
// the step runs again with the job.
//
// The record is written under the job's lease. A run that lost the job to
// another worker cannot record a step: Step then returns [ErrLeaseLost],
// whatever fn returned, and the handler returns.
//
// fn can still run twice: when the worker dies after fn returned and before
// the record was written, and when a run that lost its lease is still inside
// fn while the next one starts it. So fn is safe to repeat, as a handler is;
// what Step removes is repeating the work that is known to be done. A step
// whose work and record must be one thing writes both in a transaction:
// call Step inside postgres.Transact, with its ctx, and the record is
// committed with what fn wrote, or not at all. Commit soon after: the
// record holds the job's row, and the renewals of its lease wait behind it.
//
// name is unique in the handler, and stable: it is how the next run finds
// the step. A handler with a step per item names each after its item
// ("page-3"). Renaming a step in a deploy runs it again for the jobs that
// had finished it.
//
// Steps run in the order the handler calls them; Step does not order them,
// run them in parallel or wait between them. [Client.Retry] keeps a failed
// job's steps: the retried job continues where it stopped.
func Step(ctx context.Context, name string, fn func(ctx context.Context) error) error {
	_, err := StepValue(ctx, name, func(ctx context.Context) (struct{}, error) {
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
// T goes through encoding/json both ways, so a later run gets what JSON
// kept of it. The value is at most [MaxStepValue] bytes: a larger one fails
// the step with a [Permanent] error, since a retry would make it again.
// Changing T in a deploy changes what the jobs already in the queue decode
// to: add fields, do not repurpose them.
func StepValue[T any](ctx context.Context, name string, fn func(ctx context.Context) (T, error)) (T, error) {
	var zero T

	run, ok := ctx.Value(stepsKey{}).(*steps)
	if !ok {
		return zero, ErrStepOutsideJob
	}
	if name == "" {
		return zero, Permanent(errors.New("queue: a step needs a name"))
	}

	if stored, done := run.value(name); done {
		var value T
		if err := json.Unmarshal(stored, &value); err != nil {
			// The same bytes fail the same way on every attempt.
			return zero, Permanent(fmt.Errorf("queue: read the value of step %q of job %d: %w", name, run.job.ID, err))
		}
		return value, nil
	}

	value, err := fn(ctx)
	if err != nil {
		return zero, err
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return zero, Permanent(fmt.Errorf("queue: store the value of step %q of job %d: %w", name, run.job.ID, err))
	}
	if len(encoded) > MaxStepValue {
		return zero, Permanent(fmt.Errorf("queue: the value of step %q of job %d is %d bytes, over the %d a step may store", name, run.job.ID, len(encoded), MaxStepValue))
	}

	owned, err := run.client.recordStep(ctx, run.job, name, encoded)
	if err != nil {
		return zero, err
	}
	if !owned {
		return zero, fmt.Errorf("queue: step %q of job %d was not recorded: %w", name, run.job.ID, ErrLeaseLost)
	}
	run.finish(name, encoded)
	return value, nil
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
