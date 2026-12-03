// Package queue is a job queue on Postgres: work that must survive a crash,
// run on one worker at a time, and be retried when it fails.
//
// A kind of job is declared once, with the type of its payload and what
// holds for every job of it:
//
//	var KindReceipt = queue.Kind[Receipt]{Name: "orders.send_receipt", Queue: "mail"}
//
// A job is a row. It is enqueued in the same transaction as the change that
// causes it, so it exists exactly when that change is committed:
//
//	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
//	    if err := orders.MarkPaid(ctx, tx, id); err != nil {
//	        return err
//	    }
//	    _, _, err := KindReceipt.EnqueueTx(ctx, jobs, tx, Receipt{OrderID: id})
//	    return err
//	})
//
// A [Worker] claims jobs with FOR UPDATE SKIP LOCKED, so any number of
// replicas share a queue without a job running twice at once:
//
//	worker := jobs.Worker(logger, queue.Queues{"default": 10, "mail": 2})
//	KindReceipt.Register(worker, receipts.Send)
//	// run it with lifecycle, next to or instead of the HTTP server
//
// The functions that take the kind as a string ([Client.EnqueueTx],
// [Register], [Worker.Handle]) are the layer under [Kind], for a kind that
// is only known at run time.
//
// # What a job is promised
//
// At least once. A claim is a lease with a token: the worker renews it while
// the handler runs, and every write that ends the job names the token. A
// worker that stalls past its lease loses the job to another one, its
// handler's context is canceled, and its late result is discarded. A worker
// that cannot renew, because it lost the database, cancels its handler
// before the lease runs out. Handlers therefore have to be safe to run
// again; a kind that declares one attempt is not retried after a failure,
// which narrows when that happens and does not end it (see [Kind]).
//
// A handler that returns an error is retried later, waiting longer each time,
// until its attempts run out. Then the job is failed, and stays in the table
// until someone looks at it. [WithOnGiveUp] tells the application, in the
// same transaction.
//
// # Schema
//
// The queue owns one table, medusa_jobs. [Install] creates and upgrades it,
// and is safe to run on every deploy, next to the application's migrations.
package queue

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/internal/install"
)

// Defaults for a job enqueued without the matching option.
const (
	// DefaultQueue is the queue a job goes to without In.
	DefaultQueue = "default"

	// DefaultMaxAttempts is how many times a job runs before it is failed.
	DefaultMaxAttempts = 3
)

//go:embed schema.sql
var schema string

//go:embed schema_indexes.sql
var schemaIndexes string

// installLock serializes Install across the replicas of a deploy.
const installLock = "medusa_jobs_install"

// Install creates the queue's table and indexes, or adds what a newer version
// needs. Every statement is idempotent, so run it on every deploy, as part of
// the migration step and never on API startup.
//
// A statement waits at most five seconds to get its lock on the table, so
// the workers and the enqueues do not queue behind an Install that is itself
// waiting behind a long transaction. Past that, Install rolls back what it
// had not committed and returns an error (its cause is the SQLSTATE 55P03):
// run it again. The timeout bounds the wait for a lock, not its use: an
// index a new version adds is built while writes to the table wait.
func Install(ctx context.Context, conn postgres.Conn) error {
	if err := install.Run(ctx, conn, installLock, schema, install.LockTimeout); err != nil {
		return fmt.Errorf("queue: install schema: %w", err)
	}
	// In a transaction of its own: writes to the table wait while an index
	// is built, and the lock of the columns above is not held for it.
	if err := install.Run(ctx, conn, installLock, schemaIndexes, install.LockTimeout); err != nil {
		return fmt.Errorf("queue: install indexes: %w", err)
	}
	return nil
}

// Client enqueues jobs and builds workers. It is safe for concurrent use.
type Client struct {
	conn      postgres.Conn
	correlate func(context.Context) string
	metadata  func(context.Context) map[string]string

	// admitLockWait replaces defaultAdmitLockTimeout, in tests.
	admitLockWait time.Duration

	// silent is a client that neither notifies nor listens (WithoutNotify).
	silent bool
}

// notifyChannel is where an enqueue says which queue has a job that is
// due, and where the workers listen.
const notifyChannel = "medusa_jobs"

// WithoutNotify makes the client's enqueues send no notification, and its
// workers listen to none: a job is found at a worker's next poll, as before
// notifications.
//
// A commit that notified takes a lock, one for the whole server, until it
// is on disk: the transactions that enqueue then commit one at a time,
// and their rate is bounded by how long a commit takes. The option is for
// a service that is near that rate, and for one whose workers cannot
// listen (PgBouncer in transaction mode, with no [WithNotifyConnect]),
// where the lock buys nothing. Set it on the client that enqueues: workers
// built on another client still listen, and hear the other enqueuers.
func WithoutNotify() ClientOption {
	return func(c *Client) { c.silent = true }
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithCorrelationID sets how a job learns the ID of the request that
// enqueued it, usually medusa.RequestIDFrom. The worker hands it back to
// [WithJobContext], so one ID follows the work from the request into the job.
func WithCorrelationID(from func(context.Context) string) ClientOption {
	return func(c *Client) { c.correlate = from }
}

// WithMetadata sets what a job records about the context it was enqueued
// from, beyond the correlation ID: usually who caused it (the subject and
// the tenant of the request), so the handler can run as them. The worker
// hands it back as [Job.Metadata]. It is stored in plain text with the job:
// identifiers, never credentials.
func WithMetadata(from func(context.Context) map[string]string) ClientOption {
	return func(c *Client) { c.metadata = from }
}

// New builds a client on conn, the pool.
func New(conn postgres.Conn, opts ...ClientOption) *Client {
	c := &Client{
		conn:      conn,
		correlate: func(context.Context) string { return "" },
		metadata:  func(context.Context) map[string]string { return nil },
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

type enqueueOptions struct {
	queue       string
	priority    int
	maxAttempts int
	at          *time.Time
	after       time.Duration
	uniqueKey   *string
	activeKey   *string
	catchUp     time.Duration
	zone        *time.Location
	concurrency *Concurrency
}

// EnqueueOption shapes one job.
type EnqueueOption func(*enqueueOptions)

// In sends the job to a queue other than [DefaultQueue]. Queues separate
// work that must not wait behind other work, each with its own concurrency.
func In(queue string) EnqueueOption {
	return func(o *enqueueOptions) { o.queue = queue }
}

// Priority runs the job before jobs of a lower priority in its queue. The
// default is 0; negative values wait behind everything else.
func Priority(priority int) EnqueueOption {
	return func(o *enqueueOptions) { o.priority = priority }
}

// MaxAttempts sets how many times the job runs before it is failed. Use 1
// for work that must not be tried again: the job is failed after its first
// run fails, or after its worker dies in the middle of it. That is not "at
// most once": a run interrupted by a worker shutting down gets its attempt
// back and starts over, and so does a failed job put back with Retry.
//
// A kind that takes one attempt cannot depend on every enqueue saying so:
// declare it as a [Kind], once, and keep this option for the enqueue that
// differs.
func MaxAttempts(n int) EnqueueOption {
	return func(o *enqueueOptions) { o.maxAttempts = n }
}

// At runs the job no earlier than t.
func At(t time.Time) EnqueueOption {
	return func(o *enqueueOptions) { o.at = &t }
}

// After runs the job no earlier than d from now, by the database's clock.
func After(d time.Duration) EnqueueOption {
	return func(o *enqueueOptions) { o.after = d }
}

// Unique enqueues the job only if no job with this key exists, finished ones
// included. It is how the same event, or the same slot of a schedule, is
// enqueued once however many times it is reported. The key frees when the
// finished job is deleted (see [WithRetention]).
func Unique(key string) EnqueueOption {
	return func(o *enqueueOptions) { o.uniqueKey = &key }
}

// UniqueWhileActive enqueues the job only if no queued or running job has
// this key: at most one at a time, and a new one as soon as it ends.
func UniqueWhileActive(key string) EnqueueOption {
	return func(o *enqueueOptions) { o.activeKey = &key }
}

// Concurrency is a limit on how many jobs run at once, among the jobs that
// share Key in every queue. See [ConcurrencyKey].
type Concurrency struct {
	// Key names what the jobs share: "provider:stripe", "tenant:42".
	Key string

	// Limit is how many of them run at once, at least 1.
	Limit int
}

// ConcurrencyKey lets at most n jobs with this key run at once, on however
// many workers and in whatever queues they are. It is for work that shares
// something with a quota of its own: a provider that accepts four calls at
// a time, a tenant that must not take every worker.
//
// A job whose key is full waits in the queue as a job that is not due
// does, and the jobs behind it run: it holds no worker. It starts when a
// job of its key ends, in the order of each queue: at once on the worker
// where that job ran, at their next poll on the others.
//
//   - Give every job of a key the same n. A job is held while n or more
//     jobs of its key run, by its own n: with different values the smallest
//     waits for the others. The n is stored with the job, so a deploy that
//     changes it changes the jobs enqueued from then on; the ones that wait
//     or retry keep theirs.
//   - The limit holds once every worker runs a version that knows it. A
//     worker from before runs a job with a key as any other, and the new
//     ones do not count that run: deploy the workers before the code that
//     enqueues with a key.
//   - A job that waits for its key counts as ready in [Client.Stats], and
//     its age grows: an alert on the age of a queue reads a full key as a
//     queue nobody serves.
//   - A job whose worker died holds its place until its lease expires. If
//     it died after claiming the job and before running it, the attempt is
//     spent all the same, as for any job claimed by a worker that dies.
//   - The limit is on the runs the queue knows. A handler that goes on
//     after its lease was lost (see [ErrLeaseLost]) is beyond it until it
//     returns.
//   - A claim reads past the jobs it holds back. Thousands of them at the
//     head of a queue make every claim slower: give such a backlog a queue
//     of its own.
//
// For every job of a kind, declare it once in [Kind.Concurrency].
func ConcurrencyKey(key string, n int) EnqueueOption {
	return func(o *enqueueOptions) { o.concurrency = &Concurrency{Key: key, Limit: n} }
}

// CatchUp is for [Worker.Schedule] only. When a worker starts, it enqueues
// the schedule's most recent slot if that slot is at most window old and was
// never enqueued: the run a deploy or an outage skipped. Only the latest
// missed slot is made up, not every one in the window.
//
// Without it a slot that passes while no worker is running is lost, which
// for a job that runs once a day means a day. Keep window under the worker's
// retention: the slot's key is what tells a missed run from one already
// done, and it is deleted with the finished job.
func CatchUp(window time.Duration) EnqueueOption {
	return func(o *enqueueOptions) { o.catchUp = window }
}

// TimeZone is for [Worker.Schedule] only. The schedule is read on the clocks
// of loc and not in UTC: "0 9 * * mon-fri" with the location of Madrid is
// nine in the morning there, in winter and in summer.
//
//	madrid, err := time.LoadLocation("Europe/Madrid")
//	kind.Schedule(worker, "0 9 * * mon-fri", payload, queue.TimeZone(madrid))
//
// When the clocks change, a schedule that names its hours still runs once
// for what it names: the times the clocks skip run together, once, at the
// first minute after the gap, and a time they repeat runs the first time.
// A schedule that names no hour ("*/15 * * * *", "@hourly") is read on the
// clock as it is, which with a change of a whole hour is every hour that
// passes.
//
// A nil loc is UTC. The option is for Schedule: [Worker.Periodic] counts
// its intervals in UTC and panics on it.
//
// time.LoadLocation needs the time zone database: the one of the system,
// or the one the program embeds by importing time/tzdata.
func TimeZone(loc *time.Location) EnqueueOption {
	return func(o *enqueueOptions) { o.zone = loc }
}

const (
	insertJob = `
		INSERT INTO medusa_jobs (queue, kind, payload, priority, max_attempts, scheduled_for, unique_key, active_key, correlation_id, metadata, concurrency_key, concurrency_limit)
		VALUES ($1, $2, $3, $4, $5, COALESCE($6::timestamptz, now() + make_interval(secs => $7::double precision)), $8, $9, $10, $11, $12, $13)
		ON CONFLICT DO NOTHING
		RETURNING id, NULL`

	// The queue is the payload. Postgres delivers the identical
	// notifications of one transaction as one.
	insertJobAndNotify = `
		WITH job AS (
		    INSERT INTO medusa_jobs (queue, kind, payload, priority, max_attempts, scheduled_for, unique_key, active_key, correlation_id, metadata, concurrency_key, concurrency_limit)
		    VALUES ($1, $2, $3, $4, $5, COALESCE($6::timestamptz, now() + make_interval(secs => $7::double precision)), $8, $9, $10, $11, $12, $13)
		    ON CONFLICT DO NOTHING
		    RETURNING id
		)
		SELECT id, pg_notify($14, $1) FROM job`
)

// Enqueue adds a job outside a transaction. See [Client.EnqueueTx].
func (c *Client) Enqueue(ctx context.Context, kind string, payload any, opts ...EnqueueOption) (int64, bool, error) {
	return c.EnqueueTx(ctx, c.conn, kind, payload, opts...)
}

// EnqueueTx adds a job of kind with payload, encoded as JSON, through tx: the
// job is visible to workers when tx commits, and never if it rolls back.
//
// It returns the job's ID and true. When [Unique] or [UniqueWhileActive]
// finds its key taken, nothing is added and it returns 0 and false, which is
// not an error.
func (c *Client) EnqueueTx(ctx context.Context, tx postgres.Conn, kind string, payload any, opts ...EnqueueOption) (int64, bool, error) {
	if kind == "" {
		return 0, false, errors.New("queue: enqueue: kind is empty")
	}

	o := enqueueOptions{queue: DefaultQueue, maxAttempts: DefaultMaxAttempts}
	for _, opt := range opts {
		opt(&o)
	}
	if o.queue == "" || o.maxAttempts < 1 {
		return 0, false, fmt.Errorf("queue: enqueue %s: the queue must be named and the attempts at least 1 (queue %q, %d attempts)", kind, o.queue, o.maxAttempts)
	}
	// The name is what the workers are told.
	if len(o.queue) > postgres.MaxNotifyPayload {
		return 0, false, fmt.Errorf("queue: enqueue %s: the name of the queue has %d bytes, at most %d", kind, len(o.queue), postgres.MaxNotifyPayload)
	}

	var (
		concurrencyKey   *string
		concurrencyLimit *int
	)
	if limit := o.concurrency; limit != nil {
		if limit.Key == "" || limit.Limit < 1 {
			return 0, false, fmt.Errorf("queue: enqueue %s: a concurrency key must be named and allow at least 1 job (key %q, %d jobs)", kind, limit.Key, limit.Limit)
		}
		concurrencyKey, concurrencyLimit = &limit.Key, &limit.Limit
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return 0, false, fmt.Errorf("queue: enqueue %s: encode payload: %w", kind, err)
	}

	metadata := c.metadata(ctx)
	if metadata == nil {
		metadata = map[string]string{}
	}
	encodedMetadata, err := json.Marshal(metadata)
	if err != nil {
		return 0, false, fmt.Errorf("queue: enqueue %s: encode metadata: %w", kind, err)
	}

	// A job that is due now is announced to the workers, in the statement
	// that adds it: the notification is sent when tx commits, and never if
	// it rolls back. One that is for later is found by a poll when its time
	// comes.
	insert := insertJob
	args := []any{o.queue, kind, encoded, o.priority, o.maxAttempts, o.at, o.after.Seconds(), o.uniqueKey, o.activeKey, c.correlate(ctx), encodedMetadata, concurrencyKey, concurrencyLimit}
	if !c.silent && o.at == nil && o.after <= 0 {
		insert, args = insertJobAndNotify, append(args, notifyChannel)
	}

	var id int64
	// The second column of the notifying form is what pg_notify returns,
	// which is nothing.
	err = tx.QueryRow(ctx, insert, args...).Scan(&id, nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("queue: enqueue %s: %w", kind, err)
	}
	return id, true, nil
}

// Cancel ends the job that was enqueued with key, through Unique or
// UniqueWhileActive, because its work is no longer wanted. It reports
// whether there was such a job to cancel: false when it already ended, or
// never existed.
//
// A job that has not started is removed at once, and its key is free again.
//
// A job that is running is asked to stop. Its worker learns of it when it
// next renews the lease, within a third of the lease (20 seconds with the
// default), and cancels the handler's context with the cause [ErrCanceled].
// When the handler returns an error, the job is removed: it is not retried,
// and the give-up hook is not called, since nobody has to be told of an end
// they asked for. A handler that finishes its work first, and returns nil,
// succeeds as usual. So does one that ignores its context.
//
// It joins the transaction ctx carries (postgres.Transact), so a job can be
// canceled together with the change that makes it pointless. In that
// transaction call Cancel before writing the application's own rows: a
// handler that checks [Client.HoldsLease] locks the job first and its own
// rows second, and two transactions that take the same locks in opposite
// orders can deadlock, which Postgres ends by failing one of them.
//
// Cancel does not undo work. "Canceled" means the job will not run again,
// not that it had no effect: what a handler did before it heard stays done.
func (c *Client) Cancel(ctx context.Context, key string) (bool, error) {
	conn := postgres.ConnFrom(ctx, c.conn)

	// Marked first, whatever its state, then removed if it is waiting. A job
	// that changes state in between still carries the mark, and whoever
	// moves it next removes it.
	tag, err := conn.Exec(ctx, `
		UPDATE medusa_jobs
		SET cancel_requested_at = COALESCE(cancel_requested_at, now())
		WHERE status IN ('queued', 'running') AND (unique_key = $1 OR active_key = $1)`, key)
	if err != nil {
		return false, fmt.Errorf("queue: cancel %s: %w", key, err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}

	if _, err := conn.Exec(ctx, `
		DELETE FROM medusa_jobs
		WHERE status = 'queued' AND cancel_requested_at IS NOT NULL AND (unique_key = $1 OR active_key = $1)`, key); err != nil {
		return false, fmt.Errorf("queue: cancel %s: %w", key, err)
	}
	return true, nil
}

// HoldsLease reports whether job's run may still write its result: no other
// worker has taken the job over, and nobody canceled it. A run that was
// canceled keeps its lease until its handler returns, so this is what stops
// one that finishes after the cancel from publishing what it made. Call it inside postgres.Transact, with that
// transaction's context, before a write that only the current run may make:
// the job's row stays locked until the transaction ends, so the job cannot
// change hands in between. Outside a transaction the answer may be stale by
// the time it is read.
//
// Call it first in the transaction, before writing the application's own
// rows: [Client.Cancel] takes the job's lock first too, and the same order on
// both sides is what keeps them from deadlocking.
//
// For a side effect outside the database, such as an upload, check right
// before it and keep it idempotent: nothing can lock across that boundary.
func (c *Client) HoldsLease(ctx context.Context, job *Job) (bool, error) {
	var held bool
	err := postgres.ConnFrom(ctx, c.conn).QueryRow(ctx, `
		SELECT true FROM medusa_jobs
		WHERE id = $1 AND lease_token = $2::uuid AND status = 'running' AND cancel_requested_at IS NULL
		FOR SHARE`, job.ID, job.LeaseToken).Scan(&held)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("queue: check the lease of job %d: %w", job.ID, err)
	}
	return held, nil
}

// State is where a job is in its life.
type State string

// The states of a job.
const (
	// StateQueued jobs wait for their time or for a worker.
	StateQueued State = "queued"
	// StateRunning jobs are claimed by a worker.
	StateRunning State = "running"
	// StateSucceeded jobs ended well. They are deleted after the retention.
	StateSucceeded State = "succeeded"
	// StateFailed jobs were given up. They stay until retried.
	StateFailed State = "failed"
	// StateSuperseded jobs were covered by another run of a Coalesce handler.
	StateSuperseded State = "superseded"
)

// JobStatus is the state of one job.
type JobStatus struct {
	ID    int64
	State State

	// Attempts is how many times the job has been claimed.
	Attempts int

	// LastError is the error of its last failed run.
	LastError string
}

// Status returns the state of the jobs with ids, by ID. A job that is not in
// the result does not exist any more: it was canceled, or it ended and its
// retention passed. It is for an application that keeps its own record of a
// job and checks it against the queue.
func (c *Client) Status(ctx context.Context, ids ...int64) (map[int64]JobStatus, error) {
	rows, err := postgres.ConnFrom(ctx, c.conn).Query(ctx, `
		SELECT id, status, attempts, last_error FROM medusa_jobs WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("queue: status: %w", err)
	}
	defer rows.Close()

	statuses := make(map[int64]JobStatus, len(ids))
	for rows.Next() {
		var status JobStatus
		if err := rows.Scan(&status.ID, &status.State, &status.Attempts, &status.LastError); err != nil {
			return nil, fmt.Errorf("queue: status: %w", err)
		}
		statuses[status.ID] = status
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: status: %w", err)
	}
	return statuses, nil
}

// FailedJob is a job that ran out of attempts, as an operator sees it.
type FailedJob struct {
	ID        int64
	Queue     string
	Kind      string
	Payload   json.RawMessage
	Attempts  int
	LastError string
	FailedAt  time.Time

	// Steps names the steps the job finished ([Step]), sorted by their
	// bytes, as slices.Sort does. [Client.Retry]
	// keeps them and [Client.RetryFromStart] forgets them.
	Steps []string
}

// FailedFilter selects failed jobs. Empty fields match everything.
type FailedFilter struct {
	Queue string
	Kind  string

	// Limit is the most jobs returned, 100 when zero.
	Limit int

	// BeforeID returns jobs older than this one, to page through a long
	// list: pass the ID of the last job of the previous page.
	BeforeID int64
}

// Failed lists failed jobs, newest first. A failed job stays until it is
// retried: it is the record of work that did not happen, and for a job that
// must not repeat, the point where a person decides.
func (c *Client) Failed(ctx context.Context, filter FailedFilter) ([]FailedJob, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}

	rows, err := c.conn.Query(ctx, `
		SELECT id, queue, kind, payload, attempts, last_error, finished_at,
		       ARRAY(SELECT step FROM jsonb_object_keys(steps) AS step ORDER BY step COLLATE "C")
		FROM medusa_jobs
		WHERE status = 'failed'
		  AND ($1 = '' OR queue = $1)
		  AND ($2 = '' OR kind = $2)
		  AND ($3::bigint = 0 OR id < $3::bigint)
		ORDER BY id DESC
		LIMIT $4`,
		filter.Queue, filter.Kind, filter.BeforeID, limit)
	if err != nil {
		return nil, fmt.Errorf("queue: list failed jobs: %w", err)
	}
	defer rows.Close()

	var jobs []FailedJob
	for rows.Next() {
		var job FailedJob
		if err := rows.Scan(&job.ID, &job.Queue, &job.Kind, &job.Payload, &job.Attempts, &job.LastError, &job.FailedAt, &job.Steps); err != nil {
			return nil, fmt.Errorf("queue: list failed jobs: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list failed jobs: %w", err)
	}
	return jobs, nil
}

// Retry puts a failed job back in its queue, due now, with all its attempts
// again. It reports false when id is not a failed job: it does not exist, or
// someone already retried it. The steps the job finished ([Step]) stay
// finished: it continues where it stopped.
func (c *Client) Retry(ctx context.Context, id int64) (bool, error) {
	return c.retry(ctx, id, false)
}

// RetryFromStart is [Client.Retry] for a job whose finished steps are not
// to be trusted: it forgets them, and the job does all its work again. It
// is for a step that recorded a result that turned out wrong.
func (c *Client) RetryFromStart(ctx context.Context, id int64) (bool, error) {
	return c.retry(ctx, id, true)
}

func (c *Client) retry(ctx context.Context, id int64, fromStart bool) (bool, error) {
	tag, err := c.conn.Exec(ctx, `
		UPDATE medusa_jobs
		SET status = 'queued', attempts = 0, scheduled_for = now(), finished_at = NULL,
		    steps = CASE WHEN $2 THEN '{}'::jsonb ELSE steps END
		WHERE id = $1 AND status = 'failed'`, id, fromStart)
	if err != nil {
		return false, fmt.Errorf("queue: retry job %d: %w", id, err)
	}
	return tag.RowsAffected() == 1, nil
}

// Stats is the state of one queue, for dashboards and alerts.
type Stats struct {
	Queue string

	// Ready jobs are due and waiting for a worker: the queue's depth.
	Ready int64

	// Scheduled jobs are waiting for their time: a later run, or a retry.
	Scheduled int64

	Running int64

	// Failed jobs ran out of attempts. They stay until someone handles them.
	Failed int64

	// OldestReady is how long the oldest ready job has waited. It grows when
	// workers cannot keep up, whatever the depth.
	OldestReady time.Duration
}

// Stats returns the state of every queue that holds an unfinished job.
func (c *Client) Stats(ctx context.Context) ([]Stats, error) {
	rows, err := c.conn.Query(ctx, `
		SELECT queue,
		       count(*) FILTER (WHERE status = 'queued' AND scheduled_for <= now()),
		       count(*) FILTER (WHERE status = 'queued' AND scheduled_for > now()),
		       count(*) FILTER (WHERE status = 'running'),
		       count(*) FILTER (WHERE status = 'failed'),
		       COALESCE(EXTRACT(EPOCH FROM now() - min(scheduled_for) FILTER (WHERE status = 'queued' AND scheduled_for <= now())), 0)::double precision
		FROM medusa_jobs
		WHERE status IN ('queued', 'running', 'failed')
		GROUP BY queue
		ORDER BY queue`)
	if err != nil {
		return nil, fmt.Errorf("queue: stats: %w", err)
	}
	defer rows.Close()

	var stats []Stats
	for rows.Next() {
		var (
			s      Stats
			oldest float64
		)
		if err := rows.Scan(&s.Queue, &s.Ready, &s.Scheduled, &s.Running, &s.Failed, &oldest); err != nil {
			return nil, fmt.Errorf("queue: stats: %w", err)
		}
		s.OldestReady = time.Duration(oldest * float64(time.Second))
		stats = append(stats, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: stats: %w", err)
	}
	return stats, nil
}
