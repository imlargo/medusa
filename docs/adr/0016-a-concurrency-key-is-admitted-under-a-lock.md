# 0016: A job with a concurrency key is admitted under a lock

Date: 2026-12-03. Status: accepted. Builds on [0004](0004-job-queue-on-postgres.md) and [0009](0009-a-job-kind-as-a-typed-value.md).

## Context

Concurrency was per queue and per worker: `Queues{"default": 10}` on five workers is fifty jobs at once. Butter's jobs call providers that accept a few calls at a time from one account. With enough workers the jobs for one provider exceed its quota together, all are refused, and all retry together. A queue per provider does not bound it either: its concurrency is still multiplied by the number of workers.

The limit has to hold across workers, by something the jobs share and the queue does not know: a provider, a tenant.

A claim is one statement, `UPDATE ... WHERE id IN (SELECT ... FOR UPDATE SKIP LOCKED)`. Two workers run it at the same moment, each in its own snapshot. A condition "fewer than n jobs of this key are running" is true in both snapshots when one place is left, and both take a job: the limit is passed by one for every worker that claims at once. One claim can also take several jobs of a key, and none of them counts for the others, since the statement does not see its own writes.

## Decision

`queue.ConcurrencyKey(key, n)` at enqueue, and `Kind.Concurrency` to declare it once for a kind. The job stores its key and its limit. A job with a key runs in two moves.

- **The claim leaves out a key that is full.** Its condition counts the running jobs of the key and skips the job when there are `n` or more. It is what makes a job that is held back cost nothing: it stays `queued`, holds no worker, and the jobs behind it are claimed. The count can be stale, as above, so the claim only proposes.
- **The worker admits what it claimed, under a lock of the key.** In one transaction it takes an advisory lock for each key among the claimed jobs, and then, in statements that start after the locks are held, admits each job if fewer than `n` admitted jobs of its key are running. A job that does not fit goes back to the queue as it was: `queued`, the attempt returned, due when it was due. Admissions of one key happen one after the other, and each counts in a snapshot taken after the previous one committed, so the count is exact.
- **Only an admitted job counts, and only an admitted job runs.** The claim sets `admitted` to false for a job with a key, and the admission sets it. A job that is claimed and not yet admitted is `running` in the table for the length of one short transaction; its handler has not been called. The worker that dies in that window leaves a job the reaper recovers like any other.
- **The locks cannot deadlock.** They are taken in the order of their hashes, in one statement, by every worker.
- **The admission reads committed data, and does not wait forever.** Its transaction sets `READ COMMITTED` itself: with `REPEATABLE READ` as the default of a role or a database, every statement would count in a snapshot older than the locks. It gives up after five seconds without a lock (`lock_timeout`) and ten in all, and hands its jobs back where they were: a worker frozen in the middle of an admission keeps its locks for as long as its connection lives.
- **Nothing waits for an admission but the jobs it admits.** The worker starts the jobs without a key before it admits the others.
- **A worker that handed a job back claims again at once.** The job took a slot another job could have had. The second claim sees the key full and passes over it.
- **A worker claims again when a job with a key ends on it,** in every queue it serves and without waiting for their polls: the place that job leaves is for a job a claim passed over, and a key is shared by the queues. A place freed on another worker is found at the next poll.
- **A queue with no job that has a key pays nothing.** Its claim is the statement it was, with one more condition that is true for a job without a key. The transaction and the locks are only for the claims that took a job with a key.

The limit is of the key, whatever the queue and the kind. Three kinds that send mail declare the same `queue.Concurrency` value.

## Alternatives

- **A counter per key in its own table, updated by the claim.** `UPDATE counters SET running = running + 1 WHERE running < n` is exact without a lock, because Postgres checks the condition again on the row another transaction just changed. Every way a job stops running has to decrement it: success, failure, release, the reaper, a cancel, a retention delete, a row an operator fixes by hand. A missed path leaves a key that admits fewer jobs for good, and nothing shows it. Counting the rows of `medusa_jobs` cannot drift.
- **The same counter kept by a trigger.** It closes the missed paths, and puts a trigger on every update of the hottest table for a feature most queues do not use.
- **One lock for all the claims of a queue.** Exact and simple: claims run one after the other. It gives up `SKIP LOCKED`, which is what lets many workers claim from one queue without waiting for each other.
- **The advisory lock inside the claim statement.** The statement's snapshot is taken before the lock is: a worker that gets the lock just after another released it still counts in the older snapshot, and admits one too many.
- **Claim, then check and release without a lock.** Two workers that check at the same moment each see the other's job and both release, or neither sees the other and both keep theirs, depending on who committed first.
- **A window function in the claim, to take at most the free places of each key.** It would save the hand-backs of a claim that took too many. It ranks every due job of the queue before the limit applies, on every poll, and still does not settle two claims at once.
- **A limit per kind in the worker's configuration.** It is per worker, so it is multiplied again, and it cannot limit by tenant.

## Consequences

- At most `n` jobs of a key are run by the queue at once, across every worker and queue, as long as every job of the key is enqueued with the same `n`. With different values each job is held by its own. The `n` is stored with the job: a deploy that changes it changes the jobs enqueued from then on, and the ones that wait or retry keep theirs.
- The limit is on the runs the queue knows. A handler that goes on after its worker lost the lease, for up to two thirds of a lease if it watches its context, runs next to the job admitted in its place.
- The limit holds once every worker runs a version that knows it. A worker from before runs a job with a key without admitting it, and the new workers do not count that run. The workers are deployed before the code that enqueues with a key, and a rollback of the workers voids the limit for as long as it lasts.
- A job that waits for its key is `queued` and due. `Stats` counts it as ready and its age grows: `jobs_oldest_ready_seconds` and the alert on it report a key that cannot keep up the same way as a queue nobody serves. The queue admin lists it among the waiting jobs.
- A job whose worker died holds its place until its lease expires. If the worker died between the claim and the admission, the job was never run and its attempt is spent, as for any job a dying worker had just claimed: with `MaxAttempts: 1` it is given up. The reaper does not return the attempt of a job that was not admitted, because a worker from before this version, and `queuetest.RunNext`, run jobs without admitting them.
- A claim reads past every job it holds back, and counts the running jobs of its key for each. A backlog of thousands of jobs of one full key at the head of a queue slows every claim of that queue.
- While a key has a free place and a backlog, every worker with free slots claims as many of its jobs as it has slots, and hands back all but the ones that fit: two row versions for each job handed back, each time a job of the key ends. A key with a deep backlog gets a queue of its own, served with about as many slots as the key has places: that bounds both costs.
- A job handed back by an admission was claimed and returned: its `started_at` is the time of that claim until it runs.
- `queuetest.RunNext` runs the job it is asked for whatever its key: a test decides what runs.
- Three columns and an index are added to `medusa_jobs`. `Install` adds them, and runs before the workers of this version start, as `migrate` does. The columns are added in one transaction and the index is built in a second: adding a column locks the table against everything for an instant, and the build, which reads the whole table, then only makes writes wait. On a table with millions of finished jobs that is seconds in which nothing is enqueued or claimed, once. Building it without that wait is #170.
