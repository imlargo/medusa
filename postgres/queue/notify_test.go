package queue

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// listeners counts the connections that listen in the test's database.
func listeners(t *testing.T, pool *pgxpool.Pool) (n int) {
	t.Helper()
	err := pool.QueryRow(t.Context(), `
		SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid() AND query LIKE 'LISTEN %'`).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A worker that polls once an hour starts a job as it is enqueued, by
// whichever client: it heard of it.
func TestAnIdleWorkerWakesWhenAJobIsEnqueued(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	var ran atomic.Int64
	w := c.Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 2, "mail": 2}, WithPollInterval(time.Hour))
	w.Handle("report", func(context.Context, *Job) error {
		ran.Add(1)
		return nil
	})
	startWorker(t, w)
	eventually(t, "the worker to listen", func() bool { return listeners(t, pool) == 1 })

	// The API is another process, with a client of its own. The first job
	// may be found by the look every queue gets when the worker starts to
	// listen; the ones after it are only heard of.
	api := New(pool)
	for i, queue := range []string{DefaultQueue, "mail", DefaultQueue, "mail"} {
		if _, _, err := api.Enqueue(t.Context(), "report", struct{}{}, In(queue)); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the job to run without a poll", func() bool { return ran.Load() == int64(i+1) })
	}
}

// The notification is part of the enqueue's transaction: the worker hears
// of the job when it exists.
func TestAJobEnqueuedInATransactionIsHeardOfAtTheCommit(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	var ran atomic.Int64
	w := c.Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 1}, WithPollInterval(time.Hour))
	w.Handle("report", func(context.Context, *Job) error {
		ran.Add(1)
		return nil
	})
	startWorker(t, w)
	eventually(t, "the worker to listen", func() bool { return listeners(t, pool) == 1 })
	// Past the look at every queue that comes with listening.
	time.Sleep(200 * time.Millisecond)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, _, err := c.EnqueueTx(ctx, tx, "report", struct{}{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if ran.Load() != 0 {
		t.Fatal("the job ran before its transaction committed")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the job to run once committed", func() bool { return ran.Load() == 1 })
}

// A client that does not notify leaves its jobs to the poll, and its
// workers open no connection to listen.
func TestWithoutNotifyAJobWaitsForThePoll(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t, WithoutNotify())

	var ran atomic.Int64
	w := c.Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 1}, WithPollInterval(time.Hour))
	w.Handle("report", func(context.Context, *Job) error {
		ran.Add(1)
		return nil
	})
	// A second worker, of a client that does listen: it would hear a
	// notification if the silent client sent one.
	var heard atomic.Int64
	hears := New(pool).Worker(slog.New(slog.DiscardHandler), Queues{"other": 1}, WithPollInterval(time.Hour))
	hears.Handle("report", func(context.Context, *Job) error {
		heard.Add(1)
		return nil
	})
	startWorker(t, w)
	startWorker(t, hears)
	eventually(t, "the second worker to listen", func() bool { return listeners(t, pool) == 1 })
	time.Sleep(200 * time.Millisecond)

	if _, _, err := c.Enqueue(t.Context(), "report", struct{}{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Enqueue(t.Context(), "report", struct{}{}, In("other")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if ran.Load() != 0 || heard.Load() != 0 {
		t.Errorf("%d and %d jobs ran before any poll, want none: nothing was notified", ran.Load(), heard.Load())
	}
	if n := listeners(t, pool); n != 1 {
		t.Errorf("%d connections listen, want only the one of the worker that may", n)
	}
}

// A job for later is not announced: it is not due.
func TestAJobForLaterIsNotAnnounced(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, "LISTEN "+notifyChannel); err != nil {
		t.Fatal(err)
	}

	if _, _, err := c.Enqueue(ctx, "report", struct{}{}, After(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Enqueue(ctx, "report", struct{}{}, At(time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Enqueue(ctx, "report", struct{}{}, In("mail")); err != nil {
		t.Fatal(err)
	}
	// A key that is taken adds no job and announces none.
	if _, _, err := c.Enqueue(ctx, "report", struct{}{}, In("once"), Unique("k")); err != nil {
		t.Fatal(err)
	}
	if _, enqueued, err := c.Enqueue(ctx, "report", struct{}{}, In("twice"), Unique("k")); err != nil || enqueued {
		t.Fatalf("the second enqueue of a key = %t, %v", enqueued, err)
	}

	var got []string
	for {
		waitCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		notification, err := conn.WaitForNotification(waitCtx)
		cancel()
		if err != nil {
			break
		}
		got = append(got, notification.Payload)
	}
	if len(got) != 2 || got[0] != "mail" || got[1] != "once" {
		t.Errorf("heard of %v, want the two jobs that were added and are due: mail, once", got)
	}
}

// Through a pooler that cannot listen, the worker is given another way to
// the database.
func TestAWorkerListensOnTheConnectionItIsGiven(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	var dialed, ran atomic.Int64
	w := c.Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 1}, WithPollInterval(time.Hour),
		WithNotifyConnect(func(ctx context.Context) (*pgx.Conn, error) {
			dialed.Add(1)
			return pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
		}))
	w.Handle("report", func(context.Context, *Job) error {
		ran.Add(1)
		return nil
	})
	startWorker(t, w)
	eventually(t, "the worker to listen", func() bool { return listeners(t, pool) == 1 })
	time.Sleep(200 * time.Millisecond)

	if _, _, err := c.Enqueue(t.Context(), "report", struct{}{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the job to run without a poll", func() bool { return ran.Load() == 1 })
	if dialed.Load() != 1 {
		t.Errorf("the worker dialed %d times, want once", dialed.Load())
	}
}
