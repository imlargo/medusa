# 0009: A job kind is declared once, as a typed value

Date: 2026-12-03. Status: accepted. Builds on [0004](0004-job-queue-on-postgres.md).

## Context

A kind of job was a string. What holds for every job of the kind was said elsewhere, each time:

- **Attempts** are stored with the job when it is enqueued, so they were an option of each enqueue: `queue.MaxAttempts(1)`. A kind that must never repeat (it bills, it sends) depended on every caller remembering it, and a caller that forgot got three attempts without a word.
- **The queue** had the same shape (`queue.In`) and a worse failure: a job in a queue no worker serves never runs.
- **The timeout** was declared once, but in a third place, where the handler is registered.
- **The payload's type** was written at the enqueue and again at the handler, and nothing compared the two. A mismatch was a job that failed to decode, in production.

The declaration has to be usable by a process that registers no handlers: the API enqueues and the worker runs, so nothing said to `Register` reaches an enqueue.

## Decision

A kind is a value, `queue.Kind[T]`, declared once next to its payload type and its handler:

```go
var KindExport = queue.Kind[ExportJob]{Name: "report.export", MaxAttempts: 1, Timeout: 10 * time.Minute}
```

- **Everything goes through it.** `KindExport.Enqueue` and `EnqueueTx` add a job in the kind's queue with its attempts. `KindExport.Register` runs the handler under its timeout, and `Handle` does the same for a handler that also needs the `*queue.Job`. `KindExport.Schedule` and `Periodic` put it on the clock. Any process that imports the declaration enqueues with it.
- **The payload is checked by the compiler.** `T` ties the enqueue to the handler: a payload of another type does not build.
- **An option still wins**, for the one enqueue or handler that differs: `queue.MaxAttempts`, `queue.In`, `queue.Timeout`.
- **A zero field keeps the queue's default** (3 attempts, the `default` queue, no timeout). Fields can be added without breaking a declaration.
- **A wrong declaration stops the worker at startup**: `Register`, `Handle`, `Schedule` and `Periodic` panic on a kind with no name or a negative value, like the other wiring mistakes. A process that only enqueues gets it as the error of its first enqueue.
- **The string functions stay**, unchanged, as the layer under it: `Client.Enqueue`, `queue.Register`, `Worker.Schedule`. `postgres/events` uses them for its own kinds, and so does a kind that is only known at run time.

The application's own wrapper follows: `store.Enqueue[T](ctx, kind, payload)` is a generic method, which Go has since 1.27.

## Alternatives considered

- **Defaults declared by the payload type**, through a method the queue looks for (`func (ExportJob) JobDefaults() queue.Defaults`), as River does for insert options. No call site changes, and the first version of this change was built that way. It was dropped in review: the declaration is found through the dynamic type handed to each enqueue, so a schedule that passes `nil`, a raw body, a map or a pointer to a pointer gets the queue's defaults without a word, while the handler still gets the timeout. A method that is misspelled or returns the wrong type is ignored the same way. And it runs application code on a zero value, inside the worker's scheduling loop for clock jobs.
- **A registry of kinds in the package**: `queue.Declare("report.export", ...)`. Process-wide state: two clients in one process share it, tests that declare kinds collide, and a kind's defaults depend on which packages are linked.
- **Defaults given to the client** (`queue.New(conn, queue.WithKinds(...))`). The declaration lives in the feature, and it works only if the wiring remembers to pass it: the same forgetting, moved.
- **Defaults on `Register` only.** They never reach the API process.

## Consequences

- A kind declared as a `Kind` must be used through it everywhere. `jobs.Enqueue(ctx, KindExport.Name, ...)` and `queue.Register(worker, KindExport.Name, ...)` compile and carry none of what is declared: the name is exported for logs, filters and `Failed`.
- Nothing compares two declarations. Two `Kind` values with the same name and different fields compile, and each holds at its own call sites. Inside one application the kind is declared once, in the feature that owns the job, and the other features import it. A second service that enqueues the same kind cannot import an `internal` package: it declares the kind again, and keeping the two alike is on whoever changes one.
- Changing `MaxAttempts` or `Queue` changes the jobs enqueued from then on. Those already waiting keep what they were enqueued with, so a queue that is renamed must be served until it is empty. A changed `Timeout` holds for every run after the deploy.
- `MaxAttempts: 1` is not "at most once". It ends retries after a failure or a dead worker; a run interrupted by a shutdown is handed back without spending its attempt (ADR 0004, "Stopping releases") and starts over. The documentation of the option said "must never repeat", and now says what holds.
- A kind is a package variable, so it can be assigned to. Nothing stops it but review.
- `Kind` has no priority. A field can be added when a kind needs one.
