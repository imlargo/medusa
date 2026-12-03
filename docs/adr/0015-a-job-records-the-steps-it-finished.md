# 0015: A job records the steps it finished

Date: 2026-12-03. Status: accepted. Builds on [0004](0004-job-queue-on-postgres.md). Decision D14 (#85) chose to write this here over adopting DBOS or Hatchet.

## Context

A render in Butter's engine downloads its sources, encodes for minutes and uploads the result. A deploy that stops the worker during the upload sends the job back to the queue, and the next run downloads and encodes again. The queue retries whole handlers: it had no way for a handler to say which part of its work was done.

## Decision

`queue.Step(ctx, name, fn)` and `queue.StepValue[T](ctx, name, fn)`.

- **The record is a column of the job.** `medusa_jobs.steps` is a JSON object, the value of each finished step by its name. A claim returns it with the job, so a run knows what to skip without another query.
- **It is written under the lease.** The update that adds a step matches the job's ID, the run's lease token and `status = 'running'`. A run that lost the job changes no row, and `Step` returns `ErrLeaseLost`.
- **The handler's context carries the run.** `Step` takes no job and no client: the worker puts both in the context it hands the handler, after the application's own `WithJobContext`. Outside that context `Step` returns `ErrStepOutsideJob` and does not call `fn`.
- **A step is at least once, not exactly once.** A worker that dies after `fn` returned and before the record was written leaves a step that runs again. A step called inside `postgres.Transact` is recorded in that transaction, which makes the step and its record one write for work that lives in the same database.
- **A value is small.** `StepValue` stores what `fn` returned as JSON, up to 64 KiB, and fails the step permanently above that.
- **`Client.Retry` keeps the steps.** A failed job that an operator puts back continues where it stopped.

## Alternatives

- **A table of steps, one row each.** It gives a history with times and makes a step with a large value cheap to skip. It costs a second query per claim or per step, a second thing to delete with the job, and a foreign key on the hottest table. The column can become a table later behind the same two functions.
- **Steps as jobs: each stage enqueues the next.** It is what the queue already allows, and it is right when stages need their own retries, queues or concurrency. It spreads one piece of work over several kinds, and passing a value forward means putting it in the next payload. `Step` is for the handler that is one piece of work.
- **`job.Step(name, fn)` as a method.** The typed registration (`Kind[T].Register`) hands the handler its payload and not the job, so most handlers would have had to change signature to use steps.
- **Running `fn` unrecorded outside a job.** A handler called directly in a test would then work. It would also make a step called with the wrong context, in production, repeat silently on every retry. Tests run handlers through `queuetest.RunNext`, which gives them a real run.
- **A workflow engine** (DBOS, Hatchet, Temporal): branches, waits, signals. None is needed yet; D14 looks at DBOS again when a flow needs them.

## Consequences

- A handler in steps does not repeat finished work after a failure, a deploy or a dead worker.
- A step's name and the type of its value are part of what is stored: a rename repeats the step for jobs in the queue, and a changed type can fail them. Both are documented on the functions.
- `Install` adds the column, with a constant default, so it rewrites nothing. A worker with this version needs it: `migrate` runs before the workers are deployed, as the deploy already does.
- The steps of a job are visible only in its row. The queue admin does not show them yet.
