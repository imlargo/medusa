# 0009: A job kind's defaults are declared on its payload type

Date: 2026-12-03. Status: accepted. Builds on [0004](0004-job-queue-on-postgres.md).

## Context

How many times a job runs is stored with the job when it is enqueued, so it was an option of each enqueue: `queue.MaxAttempts(1)`. A kind that must never repeat (it bills, it sends) depended on every caller remembering the option, and a caller that forgot got three attempts without a word. The queue a job goes to had the same shape (`queue.In`), with a worse failure: a job in a queue no worker serves never runs. The timeout was declared once, but in a third place, where the handler is registered.

The declaration has to be readable by a process that registers no handlers. The API enqueues and the worker runs, so nothing said to `Register` reaches the enqueue.

## Decision

A payload type declares the defaults of its kind by implementing `queue.Defaulter`:

```go
func (ExportJob) JobDefaults() queue.Defaults {
    return queue.Defaults{MaxAttempts: 1, Timeout: 10 * time.Minute, Queue: "exports"}
}
```

- **Every enqueue reads it from the payload it is given**: `Enqueue`, `EnqueueTx`, and the clock (`Schedule`, `Periodic`). No call site changes, and none can forget.
- **`Register[T]` reads the timeout from `T`.** `Handle`, which has no payload type, keeps taking `queue.Timeout`.
- **An option still wins**: `queue.MaxAttempts`, `queue.In` and `queue.Timeout` override what is declared, for the one enqueue or handler that differs.
- **It is read from the type, not the value.** `JobDefaults` is called on a zero value, found on a value or a pointer receiver. The defaults of a kind cannot vary with a payload's fields, and a nil pointer payload is not called.
- **A zero field keeps the queue's default** (3 attempts, the `default` queue, no timeout).

River does the same with the `InsertOpts` method of its job arguments.

## Alternatives considered

- **A kind as a typed value**, `queue.Kind[T]{Name, MaxAttempts, Timeout}`, passed to enqueue and register (the option the issue named). It also checks the payload's type at compile time. But every function that takes a kind as a string would need a second form (`Enqueue`, `EnqueueTx`, `Register`, `Schedule`, `Periodic`, and the application's own wrappers, which cannot be generic methods), and the string forms would stay, still enqueueing without the defaults. The mistake this item removes would remain one call away.
- **A registry of kinds in the package**: `queue.Declare("report.export", ...)`. No call site changes either, but it is process-wide state: two clients in one process share it, tests that declare kinds collide, and a kind's defaults depend on which packages happen to be linked.
- **Defaults given to the client** (`queue.New(conn, queue.WithKinds(...))`). The declaration lives in the feature, and it works only if the wiring remembers to pass it: the same forgetting, moved.
- **Defaults on `Register` only.** They never reach the API process.

## Consequences

- The defaults belong to the payload type, not to the kind's name. Two kinds that share a payload type share their defaults; a kind with its own rules gets its own type, which costs a line.
- A payload that is a map or a nil has no type to declare on: such a kind uses the options.
- A subscriber's job (`postgres/events`) carries the event, not a payload type of the application: its attempts and timeout stay where they were declared once already, on `events.Subscribe`.
- An enqueue pays one small allocation to ask the type, next to an INSERT.
- The declaration is implicit at the call site: an enqueue does not show its attempts. `MaxAttempts` on the row, and the method next to the type, are where to look.
