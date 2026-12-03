# 0015: A job records the steps it finished

Date: 2026-12-03. Status: accepted. Builds on [0004](0004-job-queue-on-postgres.md). Decision D14 (#85) chose to write this here over adopting DBOS or Hatchet.

## Context

A render in Butter's engine downloads its sources, encodes for minutes and uploads the result. A deploy that stops the worker during the upload sends the job back to the queue, and the next run downloads and encodes again. The queue retries whole handlers: it had no way for a handler to say which part of its work was done.

## Decision

`queue.Step(ctx, name, fn)` and `queue.StepValue[T](ctx, name, fn)`.

- **The record is a column of the job.** `medusa_jobs.steps` is a JSON object, the value of each finished step by its name. A claim returns it with the job, so a run knows what to skip without another query.
- **It is written under the lease.** The update that adds a step matches the job's ID, the run's lease token and `status = 'running'`. A run that lost the job changes no row, and `Step` returns an error that wraps `ErrLeaseLost`, which the worker records as a lost lease and not as a failed run. `Step` also asks for the lease before it calls `fn`, so a run that already lost the job does not start the work.
- **A step that finished is recorded even if the run was stopped meanwhile.** A deploy or the handler's timeout cancels the context while `fn` works; the record is written without that cancellation, and `Step` then returns why the run ended, so the next step does not start. Without this the case the feature exists for, a deploy during the upload, would repeat the upload.
- **The handler's context carries the run.** `Step` takes no job and no client: the worker puts both in the context it hands the handler, after the application's own `WithJobContext`. Outside that context `Step` returns `ErrStepOutsideJob` and does not call `fn`.
- **A step is at least once, not exactly once.** A worker that dies after `fn` returned and before the record was written leaves a step that runs again. A step called inside `postgres.Transact` on the queue's database is recorded in that transaction, which makes the step and its record one write. The check before `fn` takes the job's row there, so the locks are taken job first and the feature's rows second, the order `Cancel` and `HoldsLease` use. The run knows the step as done only once the transaction commits. Such a step holds the job's row until the commit, with the renewals of the lease waiting behind it: it is for one short write.
- **A value is small, and is what JSON kept.** `StepValue` stores what `fn` returned as JSON, up to 64 KiB, and fails the step permanently above that. It returns the decoded copy in every run, the first too, so a field JSON drops is missing from the start and not only after a retry. A stored value that no longer decodes into the type runs the step again: failing the job instead would leave one that no retry can revive.
- **`Client.Retry` keeps the steps, `RetryFromStart` forgets them.** A failed job that an operator puts back continues where it stopped, unless a step recorded a result that turned out wrong.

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
- The steps of a job are visible only in its row. The queue admin lists the steps a job finished, and offers both retries: `POST /jobs/{id}/retry` keeps them and `?from=start` forgets them (#171).
- Steps say what one job did. A handler registered with `Coalesce` stands in for other jobs, and a run of it that skips steps an earlier attempt finished would stand in for a job of another day with part of the work undone. The app's purge runs in steps and is not coalesced for that reason.
- The steps are read with the job at every claim and rewritten at every record: tens per job, not thousands. Nothing enforces the count.
- Every step costs two statements on the job's row, one before `fn` and one after.
