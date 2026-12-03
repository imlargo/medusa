package queue

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres"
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
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the job to run once committed", func() bool { return ran.Load() == 1 })
}

// heard returns the queues announced on conn up to now. It sends a marker
// of its own and reads up to it: notifications arrive in the order of
// their commits.
func heard(t *testing.T, pool *pgxpool.Pool, conn *pgx.Conn) (queues []string) {
	t.Helper()
	const end = "\tend of what was announced"
	if err := postgres.Notify(t.Context(), pool, notifyChannel, end); err != nil {
		t.Fatal(err)
	}
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		notification, err := conn.WaitForNotification(ctx)
		cancel()
		if err != nil {
			t.Fatalf("waiting for the marker: %v", err)
		}
		if notification.Payload == end {
			return queues
		}
		queues = append(queues, notification.Payload)
	}
}

// listening opens a connection that listens to the enqueues.
func listening(t *testing.T, pool *pgxpool.Pool) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(t.Context(), "LISTEN "+notifyChannel); err != nil {
		t.Fatal(err)
	}
	return conn
}

// A client that does not notify leaves its jobs to the poll, and its
// workers open no connection to listen.
func TestAClientWithoutNotifyNeitherNotifiesNorListens(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t, WithoutNotify())
	conn := listening(t, pool)

	if _, _, err := c.Enqueue(t.Context(), "report", struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := heard(t, pool, conn); len(got) != 0 {
		t.Errorf("the client announced %v, want nothing", got)
	}
	if w := c.Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 1}); w.listener() != nil {
		t.Error("the worker of a client without notifications listens")
	}
	if w := New(pool).Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 1}); w.listener() == nil {
		t.Error("the worker of a client on a pool does not listen")
	}
}

// A job for later is not announced: it is not due.
func TestAJobForLaterIsNotAnnounced(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	conn := listening(t, pool)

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

	got := heard(t, pool, conn)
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

// The name of a queue is what the workers are told, and a notification has
// a size.
func TestAQueueWithANameTooLongForANotificationIsRefused(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)

	name := strings.Repeat("q", postgres.MaxNotifyPayload+1)
	if _, enqueued, err := c.Enqueue(t.Context(), "report", struct{}{}, In(name)); err == nil || enqueued {
		t.Errorf("Enqueue() to a queue of %d bytes = %t, %v, want an error", len(name), enqueued, err)
	}
}
