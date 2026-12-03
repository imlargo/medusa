package queue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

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
		        started_at = now()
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
		       GREATEST(EXTRACT(EPOCH FROM now() - scheduled_for), 0)::double precision, COALESCE(unique_key, active_key, ''), steps
		FROM claimed
		ORDER BY priority DESC, scheduled_for, id`

	// claimDue chooses the due jobs of the queue $1.
	claimDue = claimHead + `queue = $1 AND status = 'queued' AND scheduled_for <= now()` + claimTail

	// claimOfKind chooses the waiting jobs of the kind $1, due or not and
	// whatever their queue.
	claimOfKind = claimHead + `kind = $1 AND status = 'queued'` + claimTail
)

// claim takes up to limit due jobs of queue for owner.
func (c *Client) claim(ctx context.Context, queue string, limit int, owner string, lease time.Duration) ([]*Job, error) {
	return c.claimWith(ctx, claimDue, queue, limit, owner, lease)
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
		if err := rows.Scan(&job.ID, &job.Queue, &job.Kind, &job.Payload, &job.Attempt, &job.MaxAttempts, &job.CorrelationID, &job.Metadata, &job.LeaseToken, &job.EnqueuedAt, &waited, &job.Key, &job.steps); err != nil {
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
