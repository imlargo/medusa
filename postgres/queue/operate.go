package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/imlargo/medusa/postgres"
)

// KindStats is the state of the jobs of one kind in one queue: what
// [Stats] says of a queue, split by what the jobs do.
type KindStats struct {
	Queue string
	Kind  string

	// Ready jobs are due and waiting for a worker.
	Ready int64

	// Scheduled jobs are waiting for their time: a later run, or a retry.
	Scheduled int64

	Running int64

	// Failed jobs ran out of attempts. They stay until someone handles them.
	Failed int64
}

// KindStats returns the state of every kind that has an unfinished job, by
// queue and then by kind. It counts the table: it is for a person looking at
// the queue, not for a loop.
func (c *Client) KindStats(ctx context.Context) ([]KindStats, error) {
	rows, err := c.conn.Query(ctx, `
		SELECT queue, kind,
		       count(*) FILTER (WHERE status = 'queued' AND scheduled_for <= now()),
		       count(*) FILTER (WHERE status = 'queued' AND scheduled_for > now()),
		       count(*) FILTER (WHERE status = 'running'),
		       count(*) FILTER (WHERE status = 'failed')
		FROM medusa_jobs
		WHERE status IN ('queued', 'running', 'failed')
		GROUP BY queue, kind
		ORDER BY queue, kind`)
	if err != nil {
		return nil, fmt.Errorf("queue: stats by kind: %w", err)
	}
	defer rows.Close()

	var stats []KindStats
	for rows.Next() {
		var s KindStats
		if err := rows.Scan(&s.Queue, &s.Kind, &s.Ready, &s.Scheduled, &s.Running, &s.Failed); err != nil {
			return nil, fmt.Errorf("queue: stats by kind: %w", err)
		}
		stats = append(stats, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: stats by kind: %w", err)
	}
	return stats, nil
}

// ActiveJob is a job that has not ended, as an operator sees it: waiting
// for a worker or for its time, or running.
type ActiveJob struct {
	ID      int64
	Queue   string
	Kind    string
	Payload json.RawMessage
	State   State

	// Attempts is how many times the job has been claimed.
	Attempts    int
	MaxAttempts int

	// LastError is the error of its last failed run, when it is waiting to
	// be tried again.
	LastError string

	EnqueuedAt   time.Time
	ScheduledFor time.Time

	// StartedAt is when the current run began, and zero for a job that is
	// not running.
	StartedAt time.Time

	// CancelRequested says someone asked a running job to stop, and its
	// handler has not returned yet.
	CancelRequested bool

	// Steps names the steps the job finished so far ([Step]), sorted by
	// their bytes.
	Steps []string
}

// ActiveFilter selects jobs that have not ended. Empty fields match
// everything.
type ActiveFilter struct {
	Queue string
	Kind  string

	// State is [StateQueued] or [StateRunning], or empty for both.
	State State

	// Limit is the most jobs returned, 100 when zero.
	Limit int

	// BeforeID returns jobs older than this one, to page through a long
	// list: pass the ID of the last job of the previous page.
	BeforeID int64
}

// Active lists the jobs that are waiting or running, newest first. Like
// [Client.Failed] it reads the table by ID with no index of its own: it is
// for a person looking at the queue, not for a loop.
func (c *Client) Active(ctx context.Context, filter ActiveFilter) ([]ActiveJob, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	switch filter.State {
	case "", StateQueued, StateRunning:
	default:
		return nil, fmt.Errorf("queue: list active jobs: %q is not a state of a job that has not ended", filter.State)
	}

	rows, err := c.conn.Query(ctx, `
		SELECT id, queue, kind, payload, status, attempts, max_attempts, last_error,
		       enqueued_at, scheduled_for, started_at, cancel_requested_at IS NOT NULL,
		       ARRAY(SELECT step FROM jsonb_object_keys(steps) AS step ORDER BY step COLLATE "C")
		FROM medusa_jobs
		WHERE status IN ('queued', 'running')
		  AND ($1 = '' OR queue = $1)
		  AND ($2 = '' OR kind = $2)
		  AND ($3 = '' OR status = $3)
		  AND ($4::bigint = 0 OR id < $4::bigint)
		ORDER BY id DESC
		LIMIT $5`,
		filter.Queue, filter.Kind, string(filter.State), filter.BeforeID, limit)
	if err != nil {
		return nil, fmt.Errorf("queue: list active jobs: %w", err)
	}
	defer rows.Close()

	var jobs []ActiveJob
	for rows.Next() {
		var (
			job     ActiveJob
			started *time.Time
		)
		if err := rows.Scan(&job.ID, &job.Queue, &job.Kind, &job.Payload, &job.State, &job.Attempts, &job.MaxAttempts,
			&job.LastError, &job.EnqueuedAt, &job.ScheduledFor, &started, &job.CancelRequested, &job.Steps); err != nil {
			return nil, fmt.Errorf("queue: list active jobs: %w", err)
		}
		if started != nil && job.State == StateRunning {
			job.StartedAt = *started
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list active jobs: %w", err)
	}
	return jobs, nil
}

// CancelJob is [Client.Cancel] for a job named by its ID instead of its
// key: for an operator, who sees a job and not the key it was enqueued
// with. It reports false when the job already ended or never existed.
func (c *Client) CancelJob(ctx context.Context, id int64) (bool, error) {
	conn := postgres.ConnFrom(ctx, c.conn)

	// Marked first, whatever its state, then removed if it is waiting, as
	// Cancel does.
	tag, err := conn.Exec(ctx, `
		UPDATE medusa_jobs
		SET cancel_requested_at = COALESCE(cancel_requested_at, now())
		WHERE status IN ('queued', 'running') AND id = $1`, id)
	if err != nil {
		return false, fmt.Errorf("queue: cancel job %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}

	if _, err := conn.Exec(ctx, `
		DELETE FROM medusa_jobs
		WHERE status = 'queued' AND cancel_requested_at IS NOT NULL AND id = $1`, id); err != nil {
		return false, fmt.Errorf("queue: cancel job %d: %w", id, err)
	}
	return true, nil
}
