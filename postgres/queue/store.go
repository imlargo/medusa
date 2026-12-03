package queue

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/imlargo/medusa/postgres"
)

// Every write that ends or extends a claim names the lease token, and
// reports whether it matched a row. A worker whose lease expired and was
// taken over therefore cannot overwrite the new owner's job: its writes match
// nothing. Times are the database's, so workers with skewed clocks agree on
// when a lease ends.

// The claim, around the condition that chooses the jobs. RETURNING gives rows
// in no particular order, so the claimed ones are sorted again: the worker
// starts them in the order they were chosen.
const (
	claimHead = `
		WITH claimed AS (
		    UPDATE medusa_jobs
		    SET status = 'running',
		        attempts = attempts + 1,
		        lease_token = gen_random_uuid(),
		        lease_owner = $3,
		        lease_expires = now() + make_interval(secs => $4::double precision),
		        started_at = now(),
		        admitted = (concurrency_key IS NULL)
		    WHERE id IN (
		        SELECT id FROM medusa_jobs
		        WHERE `
	claimTail = `
		        ORDER BY priority DESC, scheduled_for, id
		        LIMIT $2
		        FOR UPDATE SKIP LOCKED
		    )
		    RETURNING *
		)
		SELECT id, queue, kind, payload, attempts, max_attempts, correlation_id, metadata, lease_token::text, enqueued_at,
		       GREATEST(EXTRACT(EPOCH FROM now() - scheduled_for), 0)::double precision, COALESCE(unique_key, active_key, ''), steps,
		       COALESCE(concurrency_key, ''), COALESCE(concurrency_limit, 0)
		FROM claimed
		ORDER BY priority DESC, scheduled_for, id`

	// claimDue chooses the due jobs of the queue $1, apart from those whose
	// concurrency key is full. The count is of the statement's snapshot, so
	// two workers can both read a place as free: admit decides.
	claimDue = claimHead + `queue = $1 AND status = 'queued' AND scheduled_for <= now()
		          AND (concurrency_key IS NULL OR concurrency_limit > (
		              SELECT count(*) FROM medusa_jobs AS running
		              WHERE running.concurrency_key = medusa_jobs.concurrency_key AND running.status = 'running'
		          ))` + claimTail

	// claimOfKind chooses the waiting jobs of the kind $1, due or not and
	// whatever their queue.
	claimOfKind = claimHead + `kind = $1 AND status = 'queued'` + claimTail
)

// defaultAdmitLockTimeout is how long an admission waits for the lock of a
// key before it gives up.
const defaultAdmitLockTimeout = 5 * time.Second

func (c *Client) admitLockTimeout() time.Duration {
	if c.admitLockWait > 0 {
		return c.admitLockWait
	}
	return defaultAdmitLockTimeout
}

// concurrencyLocks is the first key of the advisory locks that admissions
// take, one per concurrency key: the second is the hash of the key. The
// locks with two keys are apart from the ones with a single 64-bit key,
// which Install and the applications use.
const concurrencyLocks = 0x6d6a6f62

// admit decides which of the claimed jobs with a concurrency key run, and
// hands the others back to the queue as if they had not been claimed. held
// is how many it handed back because their key was full after all. A job
// without a key is returned as it came.
//
// The claim leaves out a key that is full, but it counts in the snapshot of
// its statement: two workers that claim at once both see the last place
// free, and one claim can take more jobs of a key than it has places. So a
// claimed job with a key is not run yet. Under a lock of its key, in a
// statement that starts after the lock is held, the jobs of the key that
// were admitted and still run are counted, and the job is admitted if there
// is room. Whoever admitted before has committed by then, and whoever
// admits next waits for this transaction: the count is exact.
func (c *Client) admit(ctx context.Context, claimed []*Job) (run []*Job, held int, err error) {
	var keys []string
	for _, job := range claimed {
		if job.concurrencyKey != "" {
			keys = append(keys, job.concurrencyKey)
		}
	}
	if len(keys) == 0 {
		return claimed, 0, nil
	}

	// A worker that froze in the middle of an admission holds the locks of
	// its keys for as long as its connection lives. The others give up
	// waiting for it and hand their jobs back, here and in the database.
	admitCtx, cancelAdmit := context.WithTimeout(ctx, writeTimeout)
	defer cancelAdmit()

	admitted := make(map[int64]bool, len(keys))
	err = postgres.Transact(admitCtx, c.conn, func(ctx context.Context) error {
		conn := postgres.ConnFrom(ctx, c.conn)

		// The count below is exact because its statement starts after the
		// locks are held. Under REPEATABLE READ, which a role or a database
		// can make the default, the whole transaction would count in a
		// snapshot older than the locks.
		if _, err := conn.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return fmt.Errorf("set the isolation of the admission: %w", err)
		}
		if _, err := conn.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", strconv.FormatInt(c.admitLockTimeout().Milliseconds(), 10)+"ms"); err != nil {
			return fmt.Errorf("bound the wait for the concurrency keys: %w", err)
		}

		// In the order of the hashes, so that two admissions with the same
		// keys never wait for each other.
		if _, err := conn.Exec(ctx, `
			SELECT pg_advisory_xact_lock($1::integer, lock)
			FROM (SELECT DISTINCT hashtext(key) AS lock FROM unnest($2::text[]) AS key ORDER BY 1) AS locks`,
			concurrencyLocks, keys); err != nil {
			return fmt.Errorf("lock the concurrency keys: %w", err)
		}

		for _, job := range claimed {
			if job.concurrencyKey == "" {
				continue
			}
			tag, err := conn.Exec(ctx, `
				UPDATE medusa_jobs
				SET admitted = true
				WHERE id = $1 AND lease_token = $2::uuid AND status = 'running'
				  AND $4 > (
				      SELECT count(*) FROM medusa_jobs AS running
				      WHERE running.concurrency_key = $3 AND running.status = 'running' AND running.admitted
				  )`,
				job.ID, job.LeaseToken, job.concurrencyKey, job.concurrencyLimit)
			if err != nil {
				return fmt.Errorf("job %d: admit: %w", job.ID, err)
			}
			if tag.RowsAffected() == 1 {
				admitted[job.ID] = true
				continue
			}
			if err := handBack(ctx, conn, job); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// Nothing was admitted. The jobs with a key would hold their places
		// until their leases expire, and pay an attempt for it: give them
		// back where they were, also when it is the worker that is stopping.
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
		defer cancel()
		for _, job := range claimed {
			if job.concurrencyKey == "" {
				run = append(run, job)
				continue
			}
			if releaseErr := handBack(releaseCtx, c.conn, job); releaseErr != nil {
				err = errors.Join(err, releaseErr)
			}
		}
		return run, 0, fmt.Errorf("admit the jobs with a concurrency key: %w", err)
	}

	for _, job := range claimed {
		switch {
		case job.concurrencyKey == "" || admitted[job.ID]:
			run = append(run, job)
		default:
			held++
		}
	}
	return run, held, nil
}

// handBack returns a claimed job to the queue with its place in it: the
// attempt is not spent and it is due when it was. A job someone canceled in
// the meantime is removed. A job this worker no longer holds is left alone.
func handBack(ctx context.Context, conn postgres.Conn, job *Job) error {
	var canceled bool
	err := conn.QueryRow(ctx, `
		UPDATE medusa_jobs
		SET status = 'queued',
		    attempts = GREATEST(attempts - 1, 0),
		    lease_token = NULL, lease_owner = '', lease_expires = NULL
		WHERE id = $1 AND lease_token = $2::uuid AND status = 'running'
		RETURNING cancel_requested_at IS NOT NULL`,
		job.ID, job.LeaseToken).Scan(&canceled)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("job %d: hand back: %w", job.ID, err)
	}
	if canceled {
		if _, err := conn.Exec(ctx, "DELETE FROM medusa_jobs WHERE id = $1", job.ID); err != nil {
			return fmt.Errorf("job %d: hand back: %w", job.ID, err)
		}
	}
	return nil
}

// claimWith takes up to limit of the jobs query chooses for from, a queue or
// a kind, for owner.
func (c *Client) claimWith(ctx context.Context, query, from string, limit int, owner string, lease time.Duration) ([]*Job, error) {
	claimedAt := time.Now()
	rows, err := c.conn.Query(ctx, query, from, limit, owner, lease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim from %s: %w", from, err)
	}
	defer rows.Close()

	var jobs []*Job
	for rows.Next() {
		var (
			job    Job
			waited float64
		)
		if err := rows.Scan(&job.ID, &job.Queue, &job.Kind, &job.Payload, &job.Attempt, &job.MaxAttempts, &job.CorrelationID, &job.Metadata, &job.LeaseToken, &job.EnqueuedAt, &waited, &job.Key, &job.steps, &job.concurrencyKey, &job.concurrencyLimit); err != nil {
			return nil, fmt.Errorf("claim from %s: %w", from, err)
		}
		job.Waited = time.Duration(waited * float64(time.Second))
		job.claimedAt = claimedAt
		jobs = append(jobs, &job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("claim from %s: %w", from, err)
	}
	return jobs, nil
}

// renew extends the job's lease, and reports whether this worker still holds
// it and whether someone asked for the job to be canceled.
func (c *Client) renew(ctx context.Context, job *Job, lease time.Duration) (owned, canceled bool, err error) {
	err = c.conn.QueryRow(ctx, `
		UPDATE medusa_jobs
		SET lease_expires = now() + make_interval(secs => $3::double precision)
		WHERE id = $1 AND lease_token = $2::uuid AND status = 'running'
		RETURNING cancel_requested_at IS NOT NULL`,
		job.ID, job.LeaseToken, lease.Seconds()).Scan(&canceled)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("job %d: %w", job.ID, err)
	}
	return true, canceled, nil
}

// succeed ends the job.
func (c *Client) succeed(ctx context.Context, job *Job) (bool, error) {
	return c.fenced(ctx, job, `
		UPDATE medusa_jobs
		SET status = 'succeeded', finished_at = now(), active_key = NULL,
		    lease_token = NULL, lease_owner = '', lease_expires = NULL
		WHERE id = $1 AND lease_token = $2::uuid AND status = 'running'`)
}

// fail records a failed run: back to the queue after retryIn while attempts
// remain and the failure is not permanent, failed for good otherwise. A job
// failed for good is handed to onGiveUp in the same transaction; if that
// returns an error nothing is recorded, and the reaper gives the job up again
// once its lease expires. A job someone canceled is removed instead, whatever
// the failure, and nobody is told: its end was asked for.
func (c *Client) fail(ctx context.Context, job *Job, cause error, permanent bool, retryIn time.Duration, onGiveUp GiveUpFunc) (bool, error) {
	owned := false
	err := postgres.Transact(ctx, c.conn, func(ctx context.Context) error {
		var (
			status   string
			canceled bool
		)
		conn := postgres.ConnFrom(ctx, c.conn)
		err := conn.QueryRow(ctx, `
			UPDATE medusa_jobs
			SET status        = CASE WHEN attempts < max_attempts AND NOT $4 THEN 'queued' ELSE 'failed' END,
			    scheduled_for = CASE WHEN attempts < max_attempts AND NOT $4 THEN now() + make_interval(secs => $5::double precision) ELSE scheduled_for END,
			    finished_at   = CASE WHEN attempts < max_attempts AND NOT $4 THEN NULL ELSE now() END,
			    active_key    = CASE WHEN attempts < max_attempts AND NOT $4 THEN active_key ELSE NULL END,
			    last_error = $3,
			    lease_token = NULL, lease_owner = '', lease_expires = NULL
			WHERE id = $1 AND lease_token = $2::uuid AND status = 'running'
			RETURNING status, cancel_requested_at IS NOT NULL`,
			job.ID, job.LeaseToken, cause.Error(), permanent, retryIn.Seconds()).Scan(&status, &canceled)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		owned = true

		if canceled {
			_, err := conn.Exec(ctx, "DELETE FROM medusa_jobs WHERE id = $1", job.ID)
			return err
		}
		if status == string(StateFailed) && onGiveUp != nil {
			if err := onGiveUp(ctx, job, cause); err != nil {
				return fmt.Errorf("give-up hook: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("job %d: %w", job.ID, err)
	}
	return owned, nil
}

// release hands the job back as if it had not been claimed: the attempt is
// not spent. It is due again after delay. A job someone canceled is removed
// instead of handed back.
func (c *Client) release(ctx context.Context, job *Job, delay time.Duration) (bool, error) {
	owned := false
	err := postgres.Transact(ctx, c.conn, func(ctx context.Context) error {
		conn := postgres.ConnFrom(ctx, c.conn)

		var canceled bool
		err := conn.QueryRow(ctx, `
			UPDATE medusa_jobs
			SET status = 'queued',
			    attempts = GREATEST(attempts - 1, 0),
			    scheduled_for = now() + make_interval(secs => $3::double precision),
			    lease_token = NULL, lease_owner = '', lease_expires = NULL
			WHERE id = $1 AND lease_token = $2::uuid AND status = 'running'
			RETURNING cancel_requested_at IS NOT NULL`,
			job.ID, job.LeaseToken, delay.Seconds()).Scan(&canceled)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		owned = true

		if canceled {
			_, err := conn.Exec(ctx, "DELETE FROM medusa_jobs WHERE id = $1", job.ID)
			return err
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("job %d: %w", job.ID, err)
	}
	return owned, nil
}

// fenced runs a write that only the holder of the job's lease may make, and
// reports whether this worker still is that holder.
func (c *Client) fenced(ctx context.Context, job *Job, sql string, args ...any) (bool, error) {
	tag, err := c.conn.Exec(ctx, sql, append([]any{job.ID, job.LeaseToken}, args...)...)
	if err != nil {
		return false, fmt.Errorf("job %d: %w", job.ID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// supersede retires the other due jobs of the claimed job's kind.
func (c *Client) supersede(ctx context.Context, job *Job) error {
	_, err := c.conn.Exec(ctx, `
		UPDATE medusa_jobs
		SET status = 'superseded', finished_at = now(), active_key = NULL
		WHERE queue = $1 AND kind = $2 AND status = 'queued' AND scheduled_for <= now() AND id <> $3`,
		job.Queue, job.Kind, job.ID)
	if err != nil {
		return fmt.Errorf("job %d: %w", job.ID, err)
	}
	return nil
}

// leaseExpiredMessage is the last_error of a job the reaper recovered.
const leaseExpiredMessage = "the worker stopped renewing the lease before the job ended"

// giveUpBatch is how many expired jobs one pass of the reaper gives up.
const giveUpBatch = 100

// reap recovers the running jobs of queues whose lease expired: their worker
// died or lost the database. The interrupted run counts as an attempt. A job
// with attempts left goes back to the queue. One without, such as a job that
// must not repeat (MaxAttempts(1)), is failed and handed to onGiveUp, each in
// a transaction of its own, so one job's hook failing does not hold the
// others. A job someone canceled is removed instead: its worker died before
// it could be. It returns how many jobs it requeued and how many it gave up.
func (c *Client) reap(ctx context.Context, queues []string, onGiveUp GiveUpFunc) (requeued, givenUp int64, err error) {
	// The statements below leave canceled jobs alone, so one canceled while
	// this runs waits for the next pass instead of coming back queued.
	if _, err := c.conn.Exec(ctx, `
		DELETE FROM medusa_jobs
		WHERE status = 'running' AND lease_expires < now() AND cancel_requested_at IS NOT NULL AND queue = ANY($1)`,
		queues); err != nil {
		return 0, 0, err
	}

	tag, err := c.conn.Exec(ctx, `
		UPDATE medusa_jobs
		SET status = 'queued',
		    last_error = $2,
		    lease_token = NULL, lease_owner = '', lease_expires = NULL
		WHERE id IN (
		    SELECT id FROM medusa_jobs
		    WHERE status = 'running' AND lease_expires < now() AND attempts < max_attempts AND queue = ANY($1)
		      AND cancel_requested_at IS NULL
		    FOR UPDATE SKIP LOCKED
		)`, queues, leaseExpiredMessage)
	if err != nil {
		return 0, 0, err
	}
	requeued = tag.RowsAffected()

	rows, err := c.conn.Query(ctx, `
		SELECT id FROM medusa_jobs
		WHERE status = 'running' AND lease_expires < now() AND attempts >= max_attempts AND queue = ANY($1)
		  AND cancel_requested_at IS NULL
		ORDER BY lease_expires
		LIMIT $2`, queues, giveUpBatch)
	if err != nil {
		return requeued, 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return requeued, 0, err
	}

	var failures []error
	for _, id := range ids {
		gaveUp, err := c.giveUpExpired(ctx, id, onGiveUp)
		if err != nil {
			failures = append(failures, fmt.Errorf("job %d: %w", id, err))
		}
		if gaveUp {
			givenUp++
		}
	}
	return requeued, givenUp, errors.Join(failures...)
}

// giveUpExpired fails one job whose lease expired with no attempts left, and
// hands it to onGiveUp in the same transaction. It reports false when the
// job is no longer expired, or another worker is giving it up.
func (c *Client) giveUpExpired(ctx context.Context, id int64, onGiveUp GiveUpFunc) (bool, error) {
	gaveUp := false
	err := postgres.Transact(ctx, c.conn, func(ctx context.Context) error {
		conn := postgres.ConnFrom(ctx, c.conn)

		job := Job{}
		err := conn.QueryRow(ctx, `
			SELECT id, queue, kind, payload, attempts, max_attempts, correlation_id, metadata, enqueued_at,
			       COALESCE(unique_key, active_key, '')
			FROM medusa_jobs
			WHERE id = $1 AND status = 'running' AND lease_expires < now() AND cancel_requested_at IS NULL
			FOR UPDATE SKIP LOCKED`, id,
		).Scan(&job.ID, &job.Queue, &job.Kind, &job.Payload, &job.Attempt, &job.MaxAttempts, &job.CorrelationID, &job.Metadata, &job.EnqueuedAt, &job.Key)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		if _, err := conn.Exec(ctx, `
			UPDATE medusa_jobs
			SET status = 'failed', finished_at = now(), active_key = NULL,
			    last_error = $2,
			    lease_token = NULL, lease_owner = '', lease_expires = NULL
			WHERE id = $1`, id, leaseExpiredMessage); err != nil {
			return err
		}
		gaveUp = true

		if onGiveUp != nil {
			if err := onGiveUp(ctx, &job, ErrLeaseExpired); err != nil {
				return fmt.Errorf("give-up hook: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return gaveUp, nil
}

// deleteFinished removes succeeded and superseded jobs older than retention.
// Failed jobs stay: they are the record of work that did not happen.
func (c *Client) deleteFinished(ctx context.Context, retention time.Duration) error {
	_, err := c.conn.Exec(ctx, `
		DELETE FROM medusa_jobs
		WHERE status IN ('succeeded', 'superseded')
		  AND finished_at < now() - make_interval(secs => $1::double precision)`,
		retention.Seconds())
	return err
}

// ErrSchemaOutdated is returned by [Worker.Start] when the table of the
// jobs does not exist or lacks a column this version reads: [Install] did
// not run, or ran from an older version.
var ErrSchemaOutdated = errors.New("queue: the table medusa_jobs is missing or older than this version: run queue.Install, in the migration step, before starting its workers")

// SQLSTATEs of a statement that names what the schema does not have.
const (
	undefinedTable  = "42P01"
	undefinedColumn = "42703"
)

// addedColumns are the columns schema.sql adds to a table of an earlier
// version. A test keeps the list equal to the file.
var addedColumns = []string{"metadata", "cancel_requested_at", "steps", "concurrency_key", "concurrency_limit", "admitted"}

// checkSchema reports ErrSchemaOutdated when the table lacks a column that
// Install adds. Without it a worker of a new version on an old table would
// fail every claim, and say so at every poll. Any other failure is left to
// the loops, which retry: a database that is down is not a wrong schema.
func (c *Client) checkSchema(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	_, err := c.conn.Exec(ctx, "SELECT "+strings.Join(addedColumns, ", ")+" FROM medusa_jobs LIMIT 0")
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && (pgErr.Code == undefinedTable || pgErr.Code == undefinedColumn) {
		return fmt.Errorf("%w (%s)", ErrSchemaOutdated, pgErr.Message)
	}
	return nil
}
