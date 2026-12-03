# 0017: An enqueue notifies the workers, and the poll stays

Date: 2026-12-03. Status: accepted. Builds on [0004](0004-job-queue-on-postgres.md).

## Context

A worker looked at each of its queues every two seconds. A job enqueued by a request waited a second on average before it started, which a user who waits for a mail or an export notices, and a shorter poll costs a query per queue, per worker, per interval, whether there is work or not.

Postgres has `LISTEN/NOTIFY`: a session that listens on a channel is told of each `NOTIFY` on it, when the transaction that sent it commits. River, Oban and GoodJob wake their workers with it. It has three limits that shape the design:

- A notification reaches the sessions connected at that moment. A worker that reconnects has missed what was sent meanwhile.
- A commit that notified takes a lock, one for the whole server, and keeps it until the commit is on disk. Such commits go one at a time, across every database of the server, with no group commit.
- A session behind PgBouncer in transaction mode cannot listen: the connection it listened on goes back to the pool.

## Decision

- **The `postgres` battery has a `Listener`.** One connection of its own, opened with the pool's configuration and outside the pool, a handler per channel, and a reconnect with backoff. The function given to `WithOnListening` runs each time it listens again, so its owner looks at what it missed. `postgres.Notify(ctx, conn, channel, payload)` sends, and in a transaction it sends at the commit. The websocket backplane on Postgres (#164) is its second user.
- **An enqueue notifies in the statement that adds the job,** on the channel `medusa_jobs`, with the queue as the payload. It is the same transaction: a job that rolls back is not announced, and one that commits is announced then. Postgres delivers the identical notifications of one transaction once, so a thousand jobs enqueued to one queue in one transaction are one notification.
- **Only a job that is due is announced.** One enqueued with `After` or `At`, a retry, a job handed back, a failed job an operator puts back with `Retry`: the poll finds them, when their time comes or at its next turn. A notification for them would wake every worker for nothing.
- **A worker wakes the loop of the queue it heard of,** through the channel a freed concurrency place already uses (ADR 0016). Every worker that serves the queue wakes, and one claims the job: a claim that finds nothing is one indexed query.
- **The poll stays, at its interval.** It is what makes the queue correct: it finds what no notification announces and what was announced while a worker was not connected. Notifications only shorten the wait. When the listener connects again, every queue is looked at once.
- **A worker listens when its client is built on a pool,** which is every worker today. `queue.WithNotifyConnect` gives it another way to the database when the pool goes through PgBouncer in transaction mode; without it such a worker hears nothing, with no error to show for it, and finds its jobs by polling. Its clients then take `WithoutNotify`, so no commit pays for a notification nobody hears.
- **`queue.WithoutNotify()` on a client** stops its enqueues from notifying and its workers from listening, for a service whose rate of commits is near what the lock allows, and for one whose workers cannot listen.

## Alternatives considered

- **A trigger on `medusa_jobs`.** It would also announce jobs inserted by hand. It moves a behavior of the library into the schema, where a client cannot turn it off, and `Install` would have to replace it at every change.
- **Notify after the commit, from the client.** No lock on the commit. An enqueue inside the caller's transaction (`EnqueueTx`, `store.Enqueue`) does not know when that transaction commits, and a notification sent before it wakes workers that find nothing.
- **Listen on a connection of the pool.** One connection less. It takes one from the requests for the life of the process, and a pool with `MaxConns` of one would stop.
- **A longer poll once the worker listens.** Fewer queries. The poll would then set how late a retry or a delayed job starts, and the two would need separate timers. `WithPollInterval` is there for a deployment that wants it.

## Consequences

- A job enqueued for now starts within milliseconds on an idle worker, without a change in any caller.
- Each worker holds one connection more than its pool. Count it against `max_connections`.
- A transaction that enqueues a job for now commits under the notification lock, one at a time on the whole server: the rate of such transactions is bounded by how long a commit takes, hundreds a second on a disk that takes milliseconds and fewer with a synchronous replica. A service near that rate takes `WithoutNotify`.
- A long transaction on a session that listens holds back the cleanup of the notification queue (8 GB by default) for the whole server. The listener's session runs no transaction.
- A worker of a version before this one ignores the notifications and polls. A rolling deploy needs no order.
