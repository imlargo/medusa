# Changelog

All notable changes to `github.com/imlargo/medusa/postgres`. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may break the API.

## [Unreleased]

### Fixed

- A running job that is canceled, and whose handler returns an error wrapping `queue.ErrLeaseLost` before the worker's heartbeat hears of the cancel (as a handler does that checks `HoldsLease`), is removed when the handler returns, as in `v0.8.0` and before. Since `v0.9.0` it stayed `running` until its lease expired and the reaper removed it, and the log said another worker had it. When another worker does have the job, its run is left alone, as before.

## [0.10.0] - 2026-12-03

### Added

- `postgres/onetime`: values that are read once, in a table every replica sees. `onetime.Install(ctx, conn)` creates it, in the migration step; `onetime.New(conn, prefix)` has `Put(ctx, key, value, ttl)` and `Take(ctx, key)`, the methods of the `auth` battery's `TicketStore` and the same as `redis.OneTime`, so `auth.NewTickets` works across replicas without Redis. A key is kept as its SHA-256, since it is often the ticket itself. `onetime.Purge(ctx, conn)` deletes the values nobody took in time: run it from a periodic job, every few minutes when a public route puts values.
- `postgres/backplane`: the `ws.Backplane` of a deployment with several replicas and no Redis. `backplane.Install(ctx, conn)` creates its two tables, in the migration step; `backplane.New(pool, logger, name)` goes to `ws.WithBackplane`. Who holds each socket is a row with an expiry, and a message to a replica is a notification, of any size: one too long for a notification waits in a table. Each hub holds one connection beside the pool, to listen; `backplane.WithConnect(connect)` opens it another way, for a pool behind PgBouncer in transaction mode, where a replica would hear nothing. It costs the database a write per open socket at each renewal of its claim, and a notifying commit per message between replicas: for hundreds of sockets and tens of messages a second. A renewal is bounded to ten seconds and the first subscription to thirty. Where there is a Redis, `redis.Backplane` is the one to use.
- `queue.FailedJob.Steps` and `queue.ActiveJob.Steps`: the names of the steps a job finished (`queue.Step`), sorted. `queueadmin` lists them in `/failed` and `/jobs` as `steps`, and its page shows them.
- `queueadmin`: `POST /jobs/{id}/retry?from=start` retries a failed job with `RetryFromStart`, which forgets its finished steps. The page offers it for a failed job that has steps, and its confirmation for a plain retry now says the job goes on after them.

### Changed

- `queue.Worker.Start` returns `queue.ErrSchemaOutdated` at once when `medusa_jobs` is missing or lacks a column this version reads, with what to do: run `queue.Install`. A worker that refused is not started again. Before, such a worker started and logged a failed claim at every poll.

### Fixed

- `queue.Install`, `idempotency.Install` and `flagstore.Install` wait at most five seconds to get a lock on their table. `queue.Install` runs `ALTER TABLE` on every deploy, which asks for the strongest lock also when it changes nothing: behind a transaction that was open on `medusa_jobs`, the installation waited without limit, and every claim, renewal and enqueue waited behind it. It now gives up, rolls back what it had not committed and returns an error that says to run it again (SQLSTATE 55P03). The timeout bounds the wait for a lock, not its use: an index a new version adds is still built while writes to the table wait.

## [0.9.0] - 2026-12-03

### Added

- `postgres.NewListener(pool, logger, opts...)` and `postgres.Notify(ctx, conn, channel, payload)`: `LISTEN/NOTIFY` for what can be lost. The listener holds one connection outside the pool, calls the handler of each channel (`Handle`), reconnects with backoff, and calls `WithOnListening`'s function each time it listens again. It is a `lifecycle.Server`. `Notify` in a transaction sends at the commit. `WithListenerConnect(connect)` opens that connection another way, for a pool behind PgBouncer in transaction mode. `Notify` refuses a payload over `MaxNotifyPayload` (7999 bytes) and a channel name over 63.
- `queue.TimeZone(loc)`, an option of `Worker.Schedule` and `Kind.Schedule`: the cron expression is read on the clocks of `loc` and not in UTC, so "0 9 * * *" stays nine in the morning there through daylight saving. When the clocks change, a schedule that names its hours runs once for what it names: the times the clocks skip run together, once, at the first minute after the gap, and a time they repeat runs the first time. A schedule that names no hour (`*/15 * * * *`) is read on the clock as it is. A nil `loc` is UTC, and `Periodic` panics on the option.
- Cron expressions take `@hourly`, `@daily` (`@midnight`), `@weekly`, `@monthly` and `@yearly` (`@annually`), and a month or a day of the week by the first three letters of its English name, in any case: `0 9 * * mon-fri`, `0 0 1 jan,jul *`. A range of days can end on Sunday: `sat-sun`. All were refused before.
- `queue/queueadmin`: an `http.Handler` to look at the queue and act on it without a SQL session, for the port the worker serves its metrics on. `New(jobs, logger, token, opts...)` serves `GET /queues` (ready, scheduled, running and failed jobs per queue and per kind, and the age of the oldest ready job), `GET /failed` and `GET /jobs` (failed jobs with their error, and jobs that wait or run; filtered by `queue` and `kind`, and `/jobs` by `state`; paged with `limit`, 50 by default and 500 at most, and `before`), `POST /jobs/{id}/retry` and `POST /jobs/{id}/cancel`, and a page at `/` that calls them. An error is `{"code", "error"}` with the codes `unauthorized`, `invalid_request`, `not_found` and `internal`. Every route but the page needs `Authorization: Bearer <token>`; the page is static, holds no data and keeps the token for the tab. `New` panics on a token shorter than `MinTokenLength` (32 bytes), or with a space or a line break around it. A retry and a cancel are logged. `WithoutPayloads()` leaves the payloads out, for queues that carry personal data; the error of a job is always listed as its handler returned it.
- `queue.Step(ctx, name, fn)`: a part of a handler that runs once per job. A step that returned nil is recorded in the job's row, in a write only the run that holds the lease can make, and every later run of the job skips it; a run that lost the job gets an error that wraps `ErrLeaseLost`, which the worker treats as a lost lease and not as a failure. A step that finished while the run was being stopped, by a deploy or the handler's timeout, is still recorded. `queue.StepValue[T]` also stores what the step returned, as JSON of at most 64 KiB, and returns it to the later runs; a stored value that no longer decodes into `T` runs the step again. A step is safe to repeat all the same: a worker that dies between the step's end and its record runs it again, unless the step is called inside `postgres.Transact` on the queue's database, where the record commits with what the step wrote. Outside a handler's context both return `ErrStepOutsideJob`. `Install` adds the column `steps` to `medusa_jobs`: run it, as `migrate` does, before deploying workers with this version.
- `queue.ConcurrencyKey(key, n)`, an enqueue option: at most `n` jobs with this key run at once, on however many workers and in whatever queues. A job whose key is full waits in the queue without holding a worker, and the jobs behind it run. The limit is exact across workers: a worker admits a job it claimed under a lock of its key, and hands it back, with its attempt, when another worker took the last place first. `Kind.Concurrency`, a `queue.Concurrency{Key, Limit}`, declares it for every job of a kind; kinds that call the same provider declare the same value. A job that waits for its key counts as ready in `Stats`. `Install` adds the columns `concurrency_key`, `concurrency_limit` and `admitted` and an index to `medusa_jobs`: run it, as `migrate` does, before deploying workers with this version. Building the index makes writes to the table wait, once: seconds on a table with millions of finished jobs. The limit holds once every worker runs this version, so deploy the workers before the code that enqueues with a key: a worker from before runs such a job without counting it.
- `queue.Client.RetryFromStart(ctx, id)`: `Retry` that forgets the steps the job finished. `Retry` keeps them, so a retried job continues where it stopped.
- `queue.Client.KindStats`: what `Stats` says of a queue, per kind in it, as `[]KindStats`.
- `queue.Client.Active(ctx, ActiveFilter)`: the jobs that wait or run, newest first, as `ActiveJob`: 100 unless `ActiveFilter.Limit` says otherwise.
- `queue.Client.CancelJob(ctx, id)`: `Cancel` for a job named by its ID, with the same rules. A job enqueued without a key could not be canceled before.

### Changed

- Run `queue.Install` (as `migrate` does) before deploying any process on this version, the ones that only enqueue included: it adds the columns `steps`, `concurrency_key`, `concurrency_limit` and `admitted`, which every enqueue and claim now names.
- A worker hears of a job as it is enqueued and starts it without waiting for its poll. Nothing changes in callers, and two things change in a deployment. Each worker holds one connection of its own beside the pool, to listen: count it against `max_connections`. And an enqueue of a job that is due sends a `NOTIFY` in its transaction, whose commit takes a lock of the whole server until it is on disk: transactions that enqueue commit one at a time, at a rate bounded by how long a commit takes. The poll still runs, and finds retries, delayed jobs and what a worker missed while disconnected. Through PgBouncer in transaction mode a worker cannot listen: give it `queue.WithNotifyConnect(connect)` with a direct connection, or build the client with `queue.WithoutNotify()`, which turns both sides off and leaves the queue as it was. The name of a queue is at most 7999 bytes.

### Fixed

- `queue.Client.Failed` with a `BeforeID` above 2^31 no longer fails: the parameter was read as a 32-bit number.

## [0.8.0] - 2026-12-03

### Added

- `AfterCommit(ctx, fn)`: `fn` runs once the transaction `ctx` carries has committed, and never after a rollback. Inside nested `Transact` calls it waits for the outermost commit and is dropped with its savepoint; with no transaction it runs at once. `fn` gets a context with the caller's values and without its cancellation. An error or a panic of `fn` is logged through `slog.Default()` and does not change what `Transact` returns. It is for work that can be lost, such as dropping a cache entry: work that cannot is still a job or an event enqueued inside the transaction.
- `queue.Kind[T]`: one kind of job declared once, as a value, with the type of its payload, its queue, its attempts and its timeout. `Enqueue` and `EnqueueTx` add a job in that queue with those attempts, also from a process that registers no handlers, and refuse at compile time a payload of another type. `Register` runs the handler under the timeout, and `Schedule` and `Periodic` put the kind on the clock. `queue.MaxAttempts`, `queue.In` and `queue.Timeout` still override what is declared. The functions that take a kind as a string are unchanged. `Handle` is `Register` for a handler that also takes the `*queue.Job`.
- `queue/queuetest`, for tests: `Enqueued[T](t, conn, kind)` returns the payloads of the waiting jobs of a kind, and `RunNext(t, worker, kind)` runs the next one through the handler registered on a worker that is never started, in the test's goroutine, and returns the handler's error. The job runs whether or not it is due, with the worker's job context, handler options and hooks, and its outcome is recorded.
- `events/eventstest`, for tests: `Published[T](t, conn, name)` returns the events published and not yet delivered, and `Dispatch(t, worker)` hands the next one to its subscribers, each of which then has a job for `queuetest.RunNext`.

## [0.7.0] - 2026-11-30

### Added

- `postgres/idempotency`: the store of the core's `middleware.Idempotency`, in a table of its own. `Install` creates it, `New(pool)` builds the store, and `Purge` deletes the expired rows.

## [0.6.0] - 2026-11-29

### Changed

- `queue.Client.Cancel` now also covers a job that is running, and returns true for it: the handler's context is canceled with the cause `ErrCanceled` at its worker's next lease renewal, and the job is removed without a retry and without the give-up hook. Before, it returned false and left the job alone. Run `queue.Install` before deploying workers of this version: it adds a column.
- `queue.Client.HoldsLease` is false for a run whose job was canceled, so a handler that finishes after the cancel does not write its result.

### Added

- `queue.PanicIsPermanent()`, a handler option: the job fails on its first panic, with the `*PanicError` as the give-up cause, instead of using every attempt. The default is unchanged.

## [0.5.0] - 2026-11-29

### Changed

- `queue`: a worker recovers expired jobs only in the queues it serves. Before, any worker recovered the jobs of every queue. A queue that no running worker serves keeps its expired jobs as `running` until one starts.
- `queue`: a handler's context is canceled when its job's lease cannot be renewed for two thirds of the lease, with the cause `ErrLeaseLost`. Before, a worker cut off from the database kept its handler running after another worker had taken the job.

### Added

- `queue.WithOnGiveUp`: a hook called when a job is failed for good, by its last attempt or by the reaper, inside the transaction that fails it. An error from the hook rolls the give-up back, and the reaper calls it again.
- `queue.Job.LeaseToken`, a value that is new on every claim, and `Client.HoldsLease`, to fence a run's writes against the run that replaced it.
- `queue.Job.Key`: the key the job was enqueued with.
- `queue.Client.Cancel(ctx, key)` removes a job that has not started, by its unique key.
- `queue.Client.Status(ctx, ids...)` returns the state of jobs by ID.
- `queue.IsPermanent(err)`.

## [0.4.0] - 2026-11-28

### Added

- `WithQueryObserver`: a function called around every statement, with its text and its error. It is how a tracing library joins in without this module importing one.
- `postgres/flagstore`: feature flags in a table (`Install`, `Load`, `Set`, `Delete`), the store behind the core's `flags` package.

## [0.3.0] - 2026-11-28

### Fixed

- `queue.Worker.Stop` waited for the running jobs while a queue's loop could still start one, a data race on the worker's wait group. It now waits for the loops to exit first.

### Added

- `Transact` and `ConnFrom`: a transaction that travels in the context, so repositories of packages that do not know each other share it. Nested, it is a savepoint.
- `Migrate` documents and tests what it does with a pending migration older than one already applied: it fails and applies nothing.
- `MergeMigrations` and `MustMergeMigrations`: one migration history for `Migrate` out of the migrations each feature keeps in its own package.
- `postgres/events`: an event published in the writer's transaction (`PublishTx`) is delivered to every subscriber (`Subscribe`, `Attach`) as a job of its own, retried independently, with the same event ID on every delivery. On the queue: no outbox table, no dispatcher.
- `queue.PanicError`: what a handler's panic becomes, with its stack, for `WithOnFinish`.
- `queue.WithMetadata` and `Job.Metadata`: what a job records about the context it was enqueued from, such as who caused it, handed back to the handler. `Install` adds the column to an existing table.
- `queue.CatchUp(window)` for `Worker.Schedule`: a worker that starts enqueues the schedule's most recent slot if it is inside the window and was never enqueued, so a deploy or an outage that covers the minute of a daily job no longer costs that day's run.

## [0.2.0] - 2026-11-27

### Added

- `postgres/queue`: a job queue on `FOR UPDATE SKIP LOCKED`.
  - `Install` creates and upgrades its table, `medusa_jobs`.
  - `EnqueueTx` adds a job inside the caller's transaction, with a queue, a priority, a delay, a number of attempts and unique keys.
  - `Worker` claims jobs under a lease with a fencing token, renews it, retries failures with backoff, recovers jobs whose worker died, and on shutdown hands running jobs back without spending an attempt.
  - `Schedule` runs a job at the minutes of a cron expression (UTC) and `Periodic` once per interval, each once across every replica.
  - `Failed` lists the jobs that ran out of attempts and `Retry` puts one back.
  - `Stats` reports depth, running, failed and the age of the oldest ready job per queue.

## [0.1.0] - 2026-11-04

### Added

- `Open`: a pgx pool with pool defaults the URL can override, a ping at startup and a slow query log.
- `Migrate`: goose migrations from any `fs.FS`, serialized by an advisory lock.
- `Conn`, `IsNoRows`, `IsUniqueViolation`.
- `pgtest.New`: a fresh database per test, cloned from a template migrated once.

[Unreleased]: https://github.com/imlargo/medusa/compare/postgres/v0.10.0...HEAD
[0.10.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.10.0
[0.9.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.9.0
[0.8.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.8.0
[0.7.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.7.0
[0.6.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.6.0
[0.5.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.5.0
[0.4.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.4.0
[0.3.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.3.0
[0.2.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.2.0
[0.1.0]: https://github.com/imlargo/medusa/releases/tag/postgres/v0.1.0
