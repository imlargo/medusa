package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/internal/install"
	"github.com/imlargo/medusa/postgres/pgtest"
)

// noMigrations is the application schema of these tests: the queue installs
// its own table.
var noMigrations = fstest.MapFS{"00001_init.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}

func newClient(t *testing.T, opts ...ClientOption) (*Client, *pgxpool.Pool) {
	t.Helper()

	pool := pgtest.New(t, noMigrations)
	if err := Install(t.Context(), pool); err != nil {
		t.Fatalf("Install() = %v", err)
	}
	return New(pool, opts...), pool
}

// startWorker runs w until the test ends.
func startWorker(t *testing.T, w *Worker) {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- w.Start(context.Background()) }()
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = w.Stop(stopCtx)
		if err := <-done; err != nil {
			t.Errorf("Start() = %v, want nil after Stop", err)
		}
	})
}

func fastWorker(c *Client, queues Queues, opts ...WorkerOption) *Worker {
	opts = append([]WorkerOption{
		WithPollInterval(20 * time.Millisecond),
		WithBackoff(func(int) time.Duration { return 0 }),
	}, opts...)
	return c.Worker(slog.New(slog.DiscardHandler), queues, opts...)
}

// eventually polls check until it holds.
func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type jobRow struct {
	status    string
	attempts  int
	lastError string
}

func readJob(t *testing.T, pool *pgxpool.Pool, id int64) jobRow {
	t.Helper()

	var row jobRow
	err := pool.QueryRow(t.Context(), "SELECT status, attempts, last_error FROM medusa_jobs WHERE id = $1", id).
		Scan(&row.status, &row.attempts, &row.lastError)
	if err != nil {
		t.Fatalf("read job %d: %v", id, err)
	}
	return row
}

type receipt struct {
	OrderID int `json:"order_id"`
}

func TestInstallIsIdempotent(t *testing.T) {
	t.Parallel()
	_, pool := newClient(t)

	if err := Install(t.Context(), pool); err != nil {
		t.Errorf("second Install() = %v, want nil", err)
	}
}

// Install changes the table under a lock every claim would wait behind. It
// gives up when a transaction holds the table for longer than its timeout.
func TestInstallGivesUpBehindATransactionThatHoldsTheTable(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// A report that reads the table, and is still open.
	if _, err := tx.Exec(ctx, "SELECT count(*) FROM medusa_jobs"); err != nil {
		t.Fatal(err)
	}

	began := time.Now()
	err = install.Run(ctx, pool, installLock, schema, 200*time.Millisecond)
	if !errors.Is(err, install.ErrBusy) {
		t.Fatalf("install behind an open transaction = %v, want ErrBusy", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the installation gave up after %s, want about its timeout", took)
	}

	// Meanwhile the queue was not held up for longer than that, and works.
	if _, _, err := c.Enqueue(ctx, "report", struct{}{}); err != nil {
		t.Errorf("Enqueue() after the installation gave up = %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := Install(ctx, pool); err != nil {
		t.Errorf("Install() once the transaction ended = %v", err)
	}
}

// The check a worker makes before it starts names every column the schema
// adds to an older table: one that is added later joins the list.
func TestTheSchemaCheckNamesEveryColumnInstallAdds(t *testing.T) {
	t.Parallel()

	var added []string
	for _, match := range regexp.MustCompile(`ADD COLUMN IF NOT EXISTS (\w+)`).FindAllStringSubmatch(schema, -1) {
		added = append(added, match[1])
	}
	if len(added) == 0 || !slices.Equal(added, addedColumns) {
		t.Errorf("schema.sql adds %v and the check reads %v", added, addedColumns)
	}
}

// A worker of this version on a table Install did not bring up to date
// refuses to start, once and with what to do, instead of failing every
// claim.
func TestAWorkerRefusesToStartOnATableThatIsOutdated(t *testing.T) {
	t.Parallel()

	for name, outdate := range map[string]string{
		"a column is missing":  "ALTER TABLE medusa_jobs DROP COLUMN admitted",
		"the table is missing": "DROP TABLE medusa_jobs",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, pool := newClient(t)
			if _, err := pool.Exec(t.Context(), outdate); err != nil {
				t.Fatal(err)
			}

			w := c.Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 1})
			refused := make(chan error, 1)
			go func() { refused <- w.Start(t.Context()) }()
			select {
			case err := <-refused:
				if !errors.Is(err, ErrSchemaOutdated) {
					t.Fatalf("Start() = %v, want ErrSchemaOutdated", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Start() did not refuse the table")
			}
			if err := w.Stop(t.Context()); err != nil {
				t.Errorf("Stop() of a worker that did not start = %v", err)
			}

			// Install is what brings it up to date.
			if err := Install(t.Context(), pool); err != nil {
				t.Fatal(err)
			}
			if err := c.checkSchema(t.Context()); err != nil {
				t.Errorf("the schema after Install = %v, want it current", err)
			}
		})
	}
}

func TestAJobRunsWithItsPayload(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t,
		WithCorrelationID(func(context.Context) string { return "req-1" }),
		WithMetadata(func(context.Context) map[string]string { return map[string]string{"subject": "7", "tenant": "acme"} }),
	)

	got := make(chan *Job, 1)
	var payload atomic.Int64
	w := fastWorker(c, Queues{DefaultQueue: 2}, WithJobContext(func(ctx context.Context, job *Job) context.Context {
		got <- job
		return ctx
	}))
	Register(w, "orders.send_receipt", func(_ context.Context, in receipt) error {
		payload.Store(int64(in.OrderID))
		return nil
	})
	startWorker(t, w)

	id, enqueued, err := c.Enqueue(t.Context(), "orders.send_receipt", receipt{OrderID: 42})
	if err != nil || !enqueued {
		t.Fatalf("Enqueue() = %d, %v, %v", id, enqueued, err)
	}

	eventually(t, "the job to succeed", func() bool { return readJob(t, pool, id).status == "succeeded" })
	if payload.Load() != 42 {
		t.Errorf("handler got order %d, want 42", payload.Load())
	}
	job := <-got
	if job.CorrelationID != "req-1" || job.Attempt != 1 {
		t.Errorf("job = %+v, want the correlation ID req-1 on attempt 1", job)
	}
	if job.Metadata["subject"] != "7" || job.Metadata["tenant"] != "acme" {
		t.Errorf("metadata = %v, want what the client recorded", job.Metadata)
	}
}

// The reason to keep the queue in the application's database: the job exists
// exactly when the change that causes it does.
func TestAJobEnqueuedInARolledBackTransactionDoesNotExist(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	rollback := errors.New("the order could not be saved")
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, _, err := c.EnqueueTx(ctx, tx, "orders.send_receipt", receipt{OrderID: 1}); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("BeginFunc() = %v", err)
	}

	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("jobs = %d, want none after the rollback", count)
	}
}

func TestUniqueKeys(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	first, enqueued, err := c.Enqueue(ctx, "sync", nil, Unique("sync:2026-11-27"), UniqueWhileActive("sync"))
	if err != nil || !enqueued {
		t.Fatalf("first Enqueue() = %v, %v", enqueued, err)
	}
	if id, enqueued, err := c.Enqueue(ctx, "sync", nil, Unique("sync:2026-11-27")); err != nil || enqueued || id != 0 {
		t.Errorf("Enqueue() with a taken unique key = %d, %v, %v, want 0, false, nil", id, enqueued, err)
	}
	if _, enqueued, err := c.Enqueue(ctx, "sync", nil, UniqueWhileActive("sync")); err != nil || enqueued {
		t.Errorf("Enqueue() with a taken active key = %v, %v, want false, nil", enqueued, err)
	}

	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("sync", func(context.Context, *Job) error { return nil })
	startWorker(t, w)
	eventually(t, "the first job to succeed", func() bool { return readJob(t, pool, first).status == "succeeded" })

	// The unique key outlives the job; the active key does not.
	if _, enqueued, _ := c.Enqueue(ctx, "sync", nil, Unique("sync:2026-11-27")); enqueued {
		t.Error("the unique key was free again after its job finished")
	}
	if _, enqueued, err := c.Enqueue(ctx, "sync", nil, UniqueWhileActive("sync")); err != nil || !enqueued {
		t.Errorf("Enqueue() after the active job ended = %v, %v, want true", enqueued, err)
	}
}

func TestAFailingJobIsRetriedUntilItsAttemptsRunOut(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	var runs atomic.Int32
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("flaky", func(context.Context, *Job) error {
		runs.Add(1)
		return errors.New("the provider is down")
	})
	startWorker(t, w)

	id, _, err := c.Enqueue(t.Context(), "flaky", nil, MaxAttempts(3))
	if err != nil {
		t.Fatal(err)
	}

	eventually(t, "the job to fail for good", func() bool { return readJob(t, pool, id).status == "failed" })
	row := readJob(t, pool, id)
	if runs.Load() != 3 || row.attempts != 3 {
		t.Errorf("runs = %d, attempts = %d, want 3 and 3", runs.Load(), row.attempts)
	}
	if row.lastError != "the provider is down" {
		t.Errorf("last_error = %q, want the handler's error", row.lastError)
	}
}

func TestAPermanentFailureIsNotRetried(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	var runs atomic.Int32
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("bad_input", func(context.Context, *Job) error {
		runs.Add(1)
		return Permanent(errors.New("the order does not exist"))
	})
	startWorker(t, w)

	id, _, err := c.Enqueue(t.Context(), "bad_input", nil, MaxAttempts(5))
	if err != nil {
		t.Fatal(err)
	}

	eventually(t, "the job to fail", func() bool { return readJob(t, pool, id).status == "failed" })
	if runs.Load() != 1 {
		t.Errorf("runs = %d, want 1", runs.Load())
	}
}

func TestAPanicFailsTheJobAndTheWorkerKeepsRunning(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("panics", func(context.Context, *Job) error { panic("boom") })
	w.Handle("fine", func(context.Context, *Job) error { return nil })
	startWorker(t, w)

	bad, _, _ := c.Enqueue(t.Context(), "panics", nil, MaxAttempts(1))
	good, _, _ := c.Enqueue(t.Context(), "fine", nil)

	eventually(t, "both jobs to end", func() bool {
		return readJob(t, pool, bad).status == "failed" && readJob(t, pool, good).status == "succeeded"
	})
}

func TestClaimOrderIsPriorityThenDueTime(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)
	ctx := t.Context()

	low, _, _ := c.Enqueue(ctx, "k", nil)
	high, _, _ := c.Enqueue(ctx, "k", nil, Priority(10))
	other, _, _ := c.Enqueue(ctx, "k", nil, In("other"))
	later, _, _ := c.Enqueue(ctx, "k", nil, After(time.Hour))

	claimed, _, err := c.claim(ctx, DefaultQueue, 10, "test", time.Minute)
	if err != nil {
		t.Fatalf("claim() = %v", err)
	}
	if len(claimed) != 2 || claimed[0].ID != high || claimed[1].ID != low {
		t.Errorf("claimed = %v, want the high priority job then the low one", jobIDs(claimed))
	}
	for _, job := range claimed {
		if job.ID == other || job.ID == later {
			t.Errorf("claimed job %d, which is in another queue or not due", job.ID)
		}
	}
}

// The fence: a worker that stalls past its lease loses the job, and nothing
// it writes afterwards may touch the run that replaced it.
func TestAnExpiredLeaseIsTakenOverAndItsOldHolderIsFencedOut(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	id, _, _ := c.Enqueue(ctx, "k", nil, MaxAttempts(2))

	stalled, _, err := c.claim(ctx, DefaultQueue, 1, "stalled", time.Minute)
	if err != nil || len(stalled) != 1 {
		t.Fatalf("claim() = %v, %v", jobIDs(stalled), err)
	}
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET lease_expires = now() - interval '1 second' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}

	if n, _, err := c.reap(ctx, []string{DefaultQueue}, nil); err != nil || n != 1 {
		t.Fatalf("reap() = %d, %v, want 1 job requeued", n, err)
	}
	taken, _, err := c.claim(ctx, DefaultQueue, 1, "healthy", time.Minute)
	if err != nil || len(taken) != 1 || taken[0].Attempt != 2 {
		t.Fatalf("second claim() = %v, %v, want the job on attempt 2", jobIDs(taken), err)
	}

	if owned, _, err := c.renew(ctx, stalled[0], time.Minute); err != nil || owned {
		t.Errorf("renew() by the stalled worker = %v, %v, want false", owned, err)
	}
	if owned, err := c.succeed(ctx, stalled[0]); err != nil || owned {
		t.Errorf("succeed() by the stalled worker = %v, %v, want false", owned, err)
	}
	if got := readJob(t, pool, id).status; got != "running" {
		t.Errorf("status = %q, want the new owner's run untouched", got)
	}

	if owned, err := c.succeed(ctx, taken[0]); err != nil || !owned {
		t.Errorf("succeed() by the owner = %v, %v, want true", owned, err)
	}
}

// A job that must not repeat is failed, not run again, when its worker dies.
func TestAnInterruptedJobWithOneAttemptFails(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	id, _, _ := c.Enqueue(ctx, "post_to_instagram", nil, MaxAttempts(1))
	if _, _, err := c.claim(ctx, DefaultQueue, 1, "dies", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET lease_expires = now() - interval '1 second' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}

	if _, n, err := c.reap(ctx, []string{DefaultQueue}, nil); err != nil || n != 1 {
		t.Fatalf("reap() = %d, %v, want 1 job given up", n, err)
	}
	if row := readJob(t, pool, id); row.status != "failed" || row.lastError == "" {
		t.Errorf("job = %+v, want it failed with a reason", row)
	}
}

func TestStopReleasesARunningJobWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	started := make(chan struct{})
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("slow", func(ctx context.Context, _ *Job) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})

	done := make(chan error, 1)
	go func() { done <- w.Start(context.Background()) }()

	id, _, _ := c.Enqueue(t.Context(), "slow", nil)
	<-started

	stopCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := w.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Start() = %v", err)
	}

	if row := readJob(t, pool, id); row.status != "queued" || row.attempts != 0 {
		t.Errorf("job = %+v, want it queued again with no attempt spent", row)
	}
}

func TestStopWaitsForARunningJob(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	started := make(chan struct{})
	release := make(chan struct{})
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("slow", func(context.Context, *Job) error {
		close(started)
		<-release
		return nil
	})

	done := make(chan error, 1)
	go func() { done <- w.Start(context.Background()) }()

	id, _, _ := c.Enqueue(t.Context(), "slow", nil)
	<-started

	stopped := make(chan struct{})
	go func() {
		_ = w.Stop(context.Background())
		close(stopped)
	}()

	select {
	case <-stopped:
		t.Fatal("Stop returned while a job was running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-stopped
	if err := <-done; err != nil {
		t.Errorf("Start() = %v, want nil after Stop", err)
	}

	if got := readJob(t, pool, id).status; got != "succeeded" {
		t.Errorf("status = %q, want succeeded", got)
	}
}

func TestConcurrencyIsPerQueue(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	var (
		mu      sync.Mutex
		running int
		peak    int
	)
	w := fastWorker(c, Queues{"narrow": 2})
	w.Handle("k", func(context.Context, *Job) error {
		mu.Lock()
		running++
		peak = max(peak, running)
		mu.Unlock()

		time.Sleep(50 * time.Millisecond)

		mu.Lock()
		running--
		mu.Unlock()
		return nil
	})
	startWorker(t, w)

	for range 8 {
		if _, _, err := c.Enqueue(t.Context(), "k", nil, In("narrow")); err != nil {
			t.Fatal(err)
		}
	}

	eventually(t, "every job to succeed", func() bool {
		var left int
		_ = pool.QueryRow(t.Context(), "SELECT count(*) FROM medusa_jobs WHERE status <> 'succeeded'").Scan(&left)
		return left == 0
	})
	mu.Lock()
	defer mu.Unlock()
	if peak != 2 {
		t.Errorf("peak concurrency = %d, want 2", peak)
	}
}

func TestCoalesceRunsABacklogOnce(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	for range 5 {
		if _, _, err := c.Enqueue(ctx, "track_analytics", nil); err != nil {
			t.Fatal(err)
		}
	}

	var runs atomic.Int32
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("track_analytics", func(context.Context, *Job) error {
		runs.Add(1)
		return nil
	}, Coalesce())
	startWorker(t, w)

	eventually(t, "the backlog to be settled", func() bool {
		var open int
		_ = pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs WHERE status IN ('queued', 'running')").Scan(&open)
		return open == 0
	})

	var superseded int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs WHERE status = 'superseded'").Scan(&superseded); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 1 || superseded != 4 {
		t.Errorf("runs = %d, superseded = %d, want 1 and 4", runs.Load(), superseded)
	}
}

// Two replicas schedule the same periodic job; each slot must run once.
func TestAPeriodicJobRunsOncePerSlotAcrossWorkers(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	for range 2 {
		w := fastWorker(c, Queues{DefaultQueue: 1})
		w.Handle("every_second", func(context.Context, *Job) error { return nil })
		w.Periodic("every_second", time.Second, nil)
		startWorker(t, w)
	}

	eventually(t, "two slots to be enqueued", func() bool {
		var jobs int
		_ = pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs WHERE kind = 'every_second'").Scan(&jobs)
		return jobs >= 2
	})

	var jobs, slots int
	if err := pool.QueryRow(ctx, "SELECT count(*), count(DISTINCT unique_key) FROM medusa_jobs WHERE kind = 'every_second'").Scan(&jobs, &slots); err != nil {
		t.Fatal(err)
	}
	if jobs != slots {
		t.Errorf("%d jobs for %d slots, want one job per slot", jobs, slots)
	}
}

func TestStatsReportDepthAndAge(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	old, _, _ := c.Enqueue(ctx, "k", nil, In("mail"))
	_, _, _ = c.Enqueue(ctx, "k", nil, In("mail"))
	_, _, _ = c.Enqueue(ctx, "k", nil, In("mail"), After(time.Hour))
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET scheduled_for = now() - interval '90 seconds' WHERE id = $1", old); err != nil {
		t.Fatal(err)
	}

	stats, err := c.Stats(ctx)
	if err != nil || len(stats) != 1 {
		t.Fatalf("Stats() = %+v, %v, want one queue", stats, err)
	}
	s := stats[0]
	if s.Queue != "mail" || s.Ready != 2 || s.Scheduled != 1 || s.Running != 0 || s.Failed != 0 {
		t.Errorf("stats = %+v, want mail with 2 ready and 1 scheduled", s)
	}
	if s.OldestReady < 90*time.Second || s.OldestReady > 5*time.Minute {
		t.Errorf("OldestReady = %s, want about 90s", s.OldestReady)
	}
}

func jobIDs(jobs []*Job) []int64 {
	ids := make([]int64, len(jobs))
	for i, job := range jobs {
		ids[i] = job.ID
	}
	return ids
}

func TestAFailedJobIsListedAndCanBeRetried(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	var fail atomic.Bool
	fail.Store(true)
	w := fastWorker(c, Queues{"posting": 1})
	w.Handle("post", func(context.Context, *Job) error {
		if fail.Load() {
			return errors.New("the account is disconnected")
		}
		return nil
	})
	startWorker(t, w)

	id, _, err := c.Enqueue(ctx, "post", map[string]int{"post_id": 7}, In("posting"), MaxAttempts(1))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the job to fail", func() bool { return readJob(t, pool, id).status == "failed" })

	failed, err := c.Failed(ctx, FailedFilter{Queue: "posting", Kind: "post"})
	if err != nil || len(failed) != 1 {
		t.Fatalf("Failed() = %+v, %v, want the one failed job", failed, err)
	}
	if got := failed[0]; got.ID != id || got.LastError != "the account is disconnected" || string(got.Payload) != `{"post_id": 7}` || got.FailedAt.IsZero() {
		t.Errorf("failed job = %+v", got)
	}
	if other, err := c.Failed(ctx, FailedFilter{Queue: "mail"}); err != nil || len(other) != 0 {
		t.Errorf("Failed() for another queue = %+v, %v, want none", other, err)
	}

	fail.Store(false)
	if retried, err := c.Retry(ctx, id); err != nil || !retried {
		t.Fatalf("Retry() = %v, %v, want true", retried, err)
	}
	eventually(t, "the retried job to succeed", func() bool { return readJob(t, pool, id).status == "succeeded" })

	if retried, err := c.Retry(ctx, id); err != nil || retried {
		t.Errorf("Retry() of a job that is not failed = %v, %v, want false", retried, err)
	}
}

// Two replicas hold the same schedule; each minute it names runs once.
func TestAScheduledJobIsEnqueuedOncePerMinuteAcrossWorkers(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	for range 2 {
		w := fastWorker(c, Queues{DefaultQueue: 1})
		w.Handle("every_minute", func(context.Context, *Job) error { return nil })
		w.Schedule("every_minute", "* * * * *", nil)
		w.Schedule("never", "0 0 30 2 *", nil) // February 30th
		startWorker(t, w)
	}

	eventually(t, "the current minute to be enqueued", func() bool {
		var jobs int
		_ = pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs WHERE kind = 'every_minute'").Scan(&jobs)
		return jobs >= 1
	})
	// Give the second worker's tick time to try the same minute.
	time.Sleep(1500 * time.Millisecond)

	var jobs, slots, never int
	if err := pool.QueryRow(ctx, "SELECT count(*), count(DISTINCT unique_key) FROM medusa_jobs WHERE kind = 'every_minute'").Scan(&jobs, &slots); err != nil {
		t.Fatal(err)
	}
	if jobs != slots {
		t.Errorf("%d jobs for %d minutes, want one job per minute", jobs, slots)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs WHERE kind = 'never'").Scan(&never); err != nil {
		t.Fatal(err)
	}
	if never != 0 {
		t.Errorf("jobs of a schedule that never matches = %d, want 0", never)
	}
}

// A schedule with a time zone is enqueued at its time there, and a kind's
// schedule takes the option like any other.
func TestAScheduleInATimeZoneIsEnqueuedAtItsLocalTime(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	madrid, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		t.Fatal(err)
	}
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Schedule("report.utc", "0 9 * * *", nil)
	Kind[struct{}]{Name: "report.madrid"}.Schedule(w, "0 9 * * mon-fri", struct{}{}, TimeZone(madrid))
	w.Schedule("report.unset", "0 9 * * *", nil, TimeZone(nil))

	count := func(kind string) (jobs int) {
		t.Helper()
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs WHERE kind = $1", kind).Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		return jobs
	}

	// Thursday 2027-07-15: nine in Madrid is 07:00 UTC.
	seven := time.Date(2027, 7, 15, 7, 0, 0, 0, time.UTC)
	w.enqueueScheduled(ctx, seven.Add(-time.Minute), seven)
	if count("report.madrid") != 1 || count("report.utc") != 0 || count("report.unset") != 0 {
		t.Fatalf("at 07:00 UTC: %d in Madrid, %d in UTC, %d with no zone, want only Madrid's", count("report.madrid"), count("report.utc"), count("report.unset"))
	}

	nine := time.Date(2027, 7, 15, 9, 0, 0, 0, time.UTC)
	w.enqueueScheduled(ctx, nine.Add(-time.Minute), nine)
	if count("report.madrid") != 1 || count("report.utc") != 1 || count("report.unset") != 1 {
		t.Errorf("at 09:00 UTC: %d in Madrid, %d in UTC, %d with no zone, want the two in UTC added", count("report.madrid"), count("report.utc"), count("report.unset"))
	}
}

func TestAStalledWorkerMakesUpTheMinutesItSkipped(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Schedule("every_minute", "* * * * *", nil)

	now := time.Date(2026, 11, 27, 6, 35, 0, 0, time.UTC)
	if got := w.enqueueScheduled(ctx, now.Add(-3*time.Minute), now); !got.Equal(now) {
		t.Errorf("enqueueScheduled() = %s, want %s", got, now)
	}

	var jobs int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs").Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 3 {
		t.Errorf("jobs = %d, want the 3 minutes since the last tick", jobs)
	}
}

// A deploy that has no worker up at 06:35 must not cost the daily run.
func TestAWorkerMakesUpTheLatestSlotItsDowntimeMissed(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Schedule("daily", "35 6 * * *", nil, CatchUp(2*time.Hour))
	w.Schedule("often", "*/5 * * * *", nil, CatchUp(2*time.Hour))
	w.Schedule("no_catch_up", "35 6 * * *", nil)

	count := func(kind string) (jobs int) {
		t.Helper()
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs WHERE kind = $1", kind).Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		return jobs
	}

	// The worker starts at 07:50: 06:35 is inside the window.
	start := time.Date(2026, 11, 27, 7, 50, 0, 0, time.UTC)
	if !w.enqueueMissed(ctx, start) {
		t.Fatal("enqueueMissed() = false, want every schedule handled")
	}
	if got := count("daily"); got != 1 {
		t.Errorf("daily jobs = %d, want the 06:35 run made up", got)
	}
	if got := count("often"); got != 1 {
		t.Errorf("often jobs = %d, want only its most recent slot, not the 24 in the window", got)
	}
	if got := count("no_catch_up"); got != 0 {
		t.Errorf("jobs of a schedule without CatchUp = %d, want 0", got)
	}

	var key string
	if err := pool.QueryRow(ctx, "SELECT unique_key FROM medusa_jobs WHERE kind = 'daily'").Scan(&key); err != nil {
		t.Fatal(err)
	}
	if want := "schedule:daily:2026-11-27T06:35:00Z"; key != want {
		t.Errorf("unique_key = %q, want %q: the slot's own key, so a replica cannot repeat it", key, want)
	}

	// A second replica starting later finds the slot taken.
	w.enqueueMissed(ctx, start.Add(time.Minute))
	if got := count("daily"); got != 1 {
		t.Errorf("daily jobs after a second start = %d, want still 1", got)
	}

	// Past the window the run is too old to be worth making up.
	late, _ := newClient(t)
	lw := fastWorker(late, Queues{DefaultQueue: 1})
	lw.Schedule("daily", "35 6 * * *", nil, CatchUp(2*time.Hour))
	lw.enqueueMissed(ctx, time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC))
	var lateJobs int
	if err := late.conn.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs").Scan(&lateJobs); err != nil {
		t.Fatal(err)
	}
	if lateJobs != 0 {
		t.Errorf("jobs made up outside the window = %d, want 0", lateJobs)
	}
}

// mirror is an application table that follows a job's state, as a service
// that shows the job to its users would keep.
func createMirror(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), "CREATE TABLE mirror (job_key text PRIMARY KEY, state text NOT NULL, reason text NOT NULL DEFAULT '')"); err != nil {
		t.Fatal(err)
	}
}

func mirrorState(t *testing.T, pool *pgxpool.Pool, key string) string {
	t.Helper()
	var state string
	if err := pool.QueryRow(t.Context(), "SELECT state FROM mirror WHERE job_key = $1", key).Scan(&state); err != nil {
		t.Fatalf("read mirror %s: %v", key, err)
	}
	return state
}

// The application hears of a job that is given up in the transaction that
// fails it: its own record and a follow-up job change with the job, and it
// is told once, on the last attempt only.
func TestGivingAJobUpTellsTheApplicationInTheSameTransaction(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	createMirror(t, pool)
	ctx := t.Context()

	if _, err := pool.Exec(ctx, "INSERT INTO mirror (job_key, state) VALUES ('render:7', 'running')"); err != nil {
		t.Fatal(err)
	}

	var (
		mu    sync.Mutex
		calls []Job
		cause error
	)
	worker := fastWorker(c, Queues{DefaultQueue: 1}, WithOnGiveUp(func(ctx context.Context, job *Job, err error) error {
		mu.Lock()
		calls, cause = append(calls, *job), err
		mu.Unlock()

		conn := postgres.ConnFrom(ctx, pool)
		if _, err := conn.Exec(ctx, "UPDATE mirror SET state = 'failed', reason = $2 WHERE job_key = $1", job.Key, err.Error()); err != nil {
			return err
		}
		_, _, err = c.EnqueueTx(ctx, conn, "notify", job.Key, In("callbacks"))
		return err
	}))
	failure := errors.New("the renderer crashed")
	worker.Handle("render", func(context.Context, *Job) error { return failure })
	startWorker(t, worker)

	id, _, err := c.Enqueue(ctx, "render", receipt{OrderID: 7}, Unique("render:7"), MaxAttempts(2))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the job to be given up", func() bool { return readJob(t, pool, id).status == "failed" })

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("the hook ran %d times, want once, on the last attempt", len(calls))
	}
	got := calls[0]
	if got.ID != id || got.Kind != "render" || got.Key != "render:7" || got.Attempt != 2 || string(got.Payload) != `{"order_id": 7}` && string(got.Payload) != `{"order_id":7}` {
		t.Errorf("the hook got %+v, want the job with its kind, key, payload and attempt 2", got)
	}
	if !errors.Is(cause, failure) {
		t.Errorf("the hook got cause %v, want the handler's error", cause)
	}
	if state := mirrorState(t, pool, "render:7"); state != "failed" {
		t.Errorf("mirror = %q, want failed", state)
	}
	var callbacks int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs WHERE kind = 'notify' AND queue = 'callbacks'").Scan(&callbacks); err != nil || callbacks != 1 {
		t.Errorf("callback jobs = %d, %v, want the one the hook enqueued", callbacks, err)
	}
}

// A hook that fails undoes the give-up, and what it wrote with it. The job
// is not lost: the reaper gives it up again when its lease expires.
func TestAFailingGiveUpHookRollsBackAndIsCalledAgainByTheReaper(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	createMirror(t, pool)
	ctx := t.Context()

	if _, err := pool.Exec(ctx, "INSERT INTO mirror (job_key, state) VALUES ('render:8', 'running')"); err != nil {
		t.Fatal(err)
	}
	id, _, _ := c.Enqueue(ctx, "render", nil, UniqueWhileActive("render:8"), MaxAttempts(1))
	claimed, _, err := c.claim(ctx, DefaultQueue, 1, "w", time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim() = %v, %v", jobIDs(claimed), err)
	}

	broken := errors.New("the mirror is locked")
	failing := func(ctx context.Context, job *Job, _ error) error {
		if _, err := postgres.ConnFrom(ctx, pool).Exec(ctx, "UPDATE mirror SET state = 'failed' WHERE job_key = $1", job.Key); err != nil {
			return err
		}
		return broken
	}
	if _, err := c.fail(ctx, claimed[0], errors.New("boom"), false, 0, failing); !errors.Is(err, broken) {
		t.Fatalf("fail() with a failing hook = %v, want the hook's error", err)
	}
	if row := readJob(t, pool, id); row.status != "running" {
		t.Errorf("job = %+v, want it still running: the give-up was rolled back", row)
	}
	if state := mirrorState(t, pool, "render:8"); state != "running" {
		t.Errorf("mirror = %q, want the hook's write rolled back", state)
	}

	// Its lease expires, and a worker that never registered the kind reaps it.
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET lease_expires = now() - interval '1 second' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	var reaped Job
	var cause error
	working := func(ctx context.Context, job *Job, err error) error {
		reaped, cause = *job, err
		_, execErr := postgres.ConnFrom(ctx, pool).Exec(ctx, "UPDATE mirror SET state = 'failed' WHERE job_key = $1", job.Key)
		return execErr
	}

	// A worker of another queue leaves it alone: it does not have the hook.
	if _, n, err := c.reap(ctx, []string{"other"}, working); err != nil || n != 0 {
		t.Fatalf("reap() by a worker of another queue = %d, %v, want nothing given up", n, err)
	}
	if _, n, err := c.reap(ctx, []string{DefaultQueue}, working); err != nil || n != 1 {
		t.Fatalf("reap() = %d, %v, want 1 job given up", n, err)
	}

	if reaped.ID != id || reaped.Key != "render:8" || reaped.Kind != "render" || reaped.Attempt != 1 || !errors.Is(cause, ErrLeaseExpired) {
		t.Errorf("the hook got %+v with %v, want the job and ErrLeaseExpired", reaped, cause)
	}
	if row := readJob(t, pool, id); row.status != "failed" {
		t.Errorf("job = %+v, want failed", row)
	}
	if state := mirrorState(t, pool, "render:8"); state != "failed" {
		t.Errorf("mirror = %q, want failed", state)
	}
}

// renewFails is a connection whose lease renewals fail while broken is set,
// as they do when the worker loses the database.
type renewFails struct {
	postgres.Conn
	broken atomic.Bool
}

func (c *renewFails) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if c.broken.Load() && strings.Contains(sql, "SET lease_expires") {
		return failedRow{errors.New("connection refused")}
	}
	return c.Conn.QueryRow(ctx, sql, args...)
}

type failedRow struct{ err error }

func (r failedRow) Scan(...any) error { return r.err }

// A worker cut off from the database cannot know whether it still has the
// job. Its handler is stopped before the lease runs out, so it is not still
// working when another worker takes the job over.
func TestAHandlerIsCanceledWhenItsLeaseCannotBeRenewed(t *testing.T) {
	t.Parallel()

	pool := pgtest.New(t, noMigrations)
	if err := Install(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	conn := &renewFails{Conn: pool}
	conn.broken.Store(true)
	c := New(conn)

	// The handler is stopped two thirds into the lease. The third that is
	// left is what a slow runner may take without failing the check below.
	const lease = 6 * time.Second
	type stop struct {
		cause error
		after time.Duration
	}
	stopped := make(chan stop, 1)
	worker := fastWorker(c, Queues{DefaultQueue: 1}, WithLease(lease))
	worker.Handle("upload", func(ctx context.Context, _ *Job) error {
		if !conn.broken.Load() {
			return nil // the run that takes over
		}
		start := time.Now()
		<-ctx.Done()
		stopped <- stop{cause: context.Cause(ctx), after: time.Since(start)}
		conn.broken.Store(false)
		return ctx.Err()
	})
	startWorker(t, worker)

	id, _, err := c.Enqueue(t.Context(), "upload", nil)
	if err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-stopped:
		if !errors.Is(got.cause, ErrLeaseLost) {
			t.Errorf("the handler's context ended with %v, want ErrLeaseLost", got.cause)
		}
		if got.after >= lease {
			t.Errorf("the handler was stopped after %v, want before its %v lease ran out", got.after, lease)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the handler kept running although its lease could not be renewed")
	}

	// The job is not lost: its lease expires and it runs again.
	eventually(t, "the job to run again and succeed", func() bool { return readJob(t, pool, id).status == "succeeded" })
}

// Each claim has a token of its own, which is how a run tells itself from
// the one that replaced it.
func TestTheLeaseTokenChangesOnEveryClaimAndFencesTheOldRun(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	id, _, _ := c.Enqueue(ctx, "k", nil)
	first, _, err := c.claim(ctx, DefaultQueue, 1, "a", time.Minute)
	if err != nil || len(first) != 1 || first[0].LeaseToken == "" {
		t.Fatalf("claim() = %v, %v, want a job with a lease token", jobIDs(first), err)
	}
	if held, err := c.HoldsLease(ctx, first[0]); err != nil || !held {
		t.Errorf("HoldsLease() by the holder = %v, %v, want true", held, err)
	}

	// Released and claimed again: the attempt number repeats, the token does not.
	if _, err := c.release(ctx, first[0], 0); err != nil {
		t.Fatal(err)
	}
	second, _, err := c.claim(ctx, DefaultQueue, 1, "b", time.Minute)
	if err != nil || len(second) != 1 {
		t.Fatalf("second claim() = %v, %v", jobIDs(second), err)
	}
	if second[0].Attempt != first[0].Attempt {
		t.Fatalf("attempt = %d then %d, want the same after a release", first[0].Attempt, second[0].Attempt)
	}
	if second[0].LeaseToken == first[0].LeaseToken {
		t.Error("the lease token is the same after a new claim")
	}

	if held, err := c.HoldsLease(ctx, first[0]); err != nil || held {
		t.Errorf("HoldsLease() by the old run = %v, %v, want false", held, err)
	}

	// Inside a transaction the answer holds until it ends: the job cannot be
	// reaped in between, even with its lease expired.
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET lease_expires = now() - interval '1 second' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	err = postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if held, err := c.HoldsLease(ctx, second[0]); err != nil || !held {
			t.Errorf("HoldsLease() in a transaction = %v, %v, want true", held, err)
		}
		if requeued, _, err := c.reap(context.WithoutCancel(t.Context()), []string{DefaultQueue}, nil); err != nil || requeued != 0 {
			t.Errorf("reap() while the lease is being checked = %d, %v, want the job skipped", requeued, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCancelRemovesAJobThatHasNotStarted(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	if _, _, err := c.Enqueue(ctx, "render", nil, Unique("render:1"), After(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if canceled, err := c.Cancel(ctx, "render:1"); err != nil || !canceled {
		t.Fatalf("Cancel() of a waiting job = %v, %v, want true", canceled, err)
	}
	if canceled, err := c.Cancel(ctx, "render:1"); err != nil || canceled {
		t.Errorf("Cancel() again = %v, %v, want false", canceled, err)
	}
	// The key is free.
	if _, enqueued, err := c.Enqueue(ctx, "render", nil, Unique("render:1")); err != nil || !enqueued {
		t.Errorf("Enqueue() with the canceled job's key = %v, %v, want it accepted", enqueued, err)
	}

	// A job that has started stays until its worker stops it.
	running, _, _ := c.Enqueue(ctx, "render", nil, UniqueWhileActive("render:2"))
	if _, _, err := c.claim(ctx, DefaultQueue, 2, "w", time.Minute); err != nil {
		t.Fatal(err)
	}
	if canceled, err := c.Cancel(ctx, "render:2"); err != nil || !canceled {
		t.Errorf("Cancel() of a running job = %v, %v, want true: it was asked to stop", canceled, err)
	}
	if row := readJob(t, pool, running); row.status != "running" {
		t.Errorf("job = %+v, want it still running until its worker hears", row)
	}

	// A job that ended is not there to cancel.
	done, _, _ := c.Enqueue(ctx, "render", nil, Unique("render:done"))
	finished, _, err := c.claim(ctx, DefaultQueue, 1, "w", time.Minute)
	if err != nil || len(finished) != 1 || finished[0].ID != done {
		t.Fatalf("claim() = %v, %v", jobIDs(finished), err)
	}
	if _, err := c.succeed(ctx, finished[0]); err != nil {
		t.Fatal(err)
	}
	if canceled, err := c.Cancel(ctx, "render:done"); err != nil || canceled {
		t.Errorf("Cancel() of a finished job = %v, %v, want false", canceled, err)
	}

	// Canceled with the change that makes it pointless, or not at all.
	if _, _, err := c.Enqueue(ctx, "render", nil, Unique("render:3"), After(time.Hour)); err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("rollback")
	err = postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if canceled, err := c.Cancel(ctx, "render:3"); err != nil || !canceled {
			t.Errorf("Cancel() in a transaction = %v, %v, want true", canceled, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if _, enqueued, _ := c.Enqueue(ctx, "render", nil, Unique("render:3")); enqueued {
		t.Error("the job canceled in a rolled back transaction is gone, want it kept")
	}
}

func TestStatusReportsJobsByID(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)
	ctx := t.Context()

	waiting, _, _ := c.Enqueue(ctx, "k", nil, After(time.Hour))
	failing, _, _ := c.Enqueue(ctx, "k", nil, MaxAttempts(1))
	claimed, _, err := c.claim(ctx, DefaultQueue, 1, "w", time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim() = %v, %v", jobIDs(claimed), err)
	}
	if _, err := c.fail(ctx, claimed[0], errors.New("boom"), false, 0, nil); err != nil {
		t.Fatal(err)
	}

	const missing = 1 << 40
	statuses, err := c.Status(ctx, waiting, failing, missing)
	if err != nil {
		t.Fatalf("Status() = %v", err)
	}
	if len(statuses) != 2 {
		t.Errorf("Status() returned %d jobs, want the 2 that exist", len(statuses))
	}
	if got := statuses[waiting]; got.State != StateQueued || got.Attempts != 0 {
		t.Errorf("waiting job = %+v, want queued with no attempts", got)
	}
	if got := statuses[failing]; got.State != StateFailed || got.Attempts != 1 || got.LastError != "boom" {
		t.Errorf("failed job = %+v, want failed after 1 attempt with its error", got)
	}
}

func TestIsPermanent(t *testing.T) {
	t.Parallel()

	cause := errors.New("no such order")
	if !IsPermanent(Permanent(cause)) || !IsPermanent(fmt.Errorf("send receipt: %w", Permanent(cause))) {
		t.Error("IsPermanent() = false for a permanent error, want true also when wrapped")
	}
	if IsPermanent(cause) || IsPermanent(nil) {
		t.Error("IsPermanent() = true for an ordinary error or nil, want false")
	}
}

// A panic caused by the job's own input repeats on every attempt. A handler
// that says so is not run again, and the application hears at once.
func TestAPanicEndsTheJobAtOnceWhenTheHandlerSaysItIsPermanent(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	var runs atomic.Int32
	causes := make(chan error, 4)
	worker := fastWorker(c, Queues{DefaultQueue: 2}, WithOnGiveUp(func(_ context.Context, _ *Job, cause error) error {
		causes <- cause
		return nil
	}))
	worker.Handle("render", func(context.Context, *Job) error {
		runs.Add(1)
		panic("index out of range")
	}, PanicIsPermanent())
	// The default is unchanged: a panic is an attempt like any other.
	var retried atomic.Int32
	worker.Handle("flaky", func(context.Context, *Job) error {
		if retried.Add(1) == 1 {
			panic("a dependency returned nil")
		}
		return nil
	})
	startWorker(t, worker)

	id, _, err := c.Enqueue(t.Context(), "render", nil)
	if err != nil {
		t.Fatal(err)
	}
	flaky, _, err := c.Enqueue(t.Context(), "flaky", nil)
	if err != nil {
		t.Fatal(err)
	}

	eventually(t, "the panicking job to fail", func() bool { return readJob(t, pool, id).status == "failed" })
	eventually(t, "the other job to succeed on its retry", func() bool { return readJob(t, pool, flaky).status == "succeeded" })

	if row := readJob(t, pool, id); row.attempts != 1 || runs.Load() != 1 {
		t.Errorf("job = %+v after %d runs, want it failed on its first attempt", row, runs.Load())
	}
	select {
	case cause := <-causes:
		if panicErr, ok := errors.AsType[*PanicError](cause); !ok || panicErr.Value != "index out of range" || len(panicErr.Stack) == 0 {
			t.Errorf("the give-up cause = %v, want the *PanicError with its value and stack", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the give-up hook was not called")
	}
	if got := readJob(t, pool, flaky).attempts; got != 2 {
		t.Errorf("the job without the option took %d attempts, want 2: its panic was retried", got)
	}
}

func jobExists(t *testing.T, pool *pgxpool.Pool, id int64) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM medusa_jobs WHERE id = $1)", id).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

// A long job its user no longer wants is stopped where it runs: the handler
// is told why, the job is not retried, and nobody is told it was given up.
func TestCancelStopsARunningJob(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	started := make(chan struct{}, 1)
	causes := make(chan error, 1)
	var runs, givenUp atomic.Int32
	worker := fastWorker(c, Queues{DefaultQueue: 1},
		// Renewed, and so told, every second. A shorter lease is lost on a
		// slow runner before the cancel is seen: one renewal that takes
		// longer than a third of it ends the run with ErrLeaseLost.
		WithLease(3*time.Second),
		WithOnGiveUp(func(context.Context, *Job, error) error { givenUp.Add(1); return nil }),
	)
	worker.Handle("render", func(ctx context.Context, _ *Job) error {
		runs.Add(1)
		started <- struct{}{}
		select {
		case <-ctx.Done():
			causes <- context.Cause(ctx)
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return errors.New("the handler was never told to stop")
		}
	})
	startWorker(t, worker)

	id, _, err := c.Enqueue(t.Context(), "render", nil, Unique("render:9"))
	if err != nil {
		t.Fatal(err)
	}
	<-started

	if canceled, err := c.Cancel(t.Context(), "render:9"); err != nil || !canceled {
		t.Fatalf("Cancel() of a running job = %v, %v, want true", canceled, err)
	}

	select {
	case cause := <-causes:
		if !errors.Is(cause, ErrCanceled) {
			t.Errorf("the handler's context ended with %v, want ErrCanceled", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler was not stopped")
	}

	eventually(t, "the canceled job to be removed", func() bool { return !jobExists(t, pool, id) })
	// Long enough for a retry, had one been coming.
	time.Sleep(500 * time.Millisecond)
	if runs.Load() != 1 || givenUp.Load() != 0 {
		t.Errorf("runs = %d, give-ups = %d, want one run and no give-up", runs.Load(), givenUp.Load())
	}
	if _, enqueued, err := c.Enqueue(t.Context(), "other", nil, Unique("render:9"), After(time.Hour)); err != nil || !enqueued {
		t.Errorf("Enqueue() with the canceled job's key = %v, %v, want the key free", enqueued, err)
	}
}

// A handler that checks HoldsLease hears of a cancel before the heartbeat
// does, and returns ErrLeaseLost. The job is removed when it returns, not
// left running until it is reaped.
func TestACanceledJobIsRemovedWhenItsHandlerReturnsErrLeaseLost(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	id, _, err := c.Enqueue(t.Context(), "render", nil)
	if err != nil {
		t.Fatal(err)
	}

	var givenUp atomic.Int32
	w := fastWorker(c, Queues{DefaultQueue: 1}, WithOnGiveUp(func(context.Context, *Job, error) error {
		givenUp.Add(1)
		return nil
	}))
	w.Handle("render", func(ctx context.Context, job *Job) error {
		if canceled, err := c.CancelJob(ctx, job.ID); err != nil || !canceled {
			t.Errorf("CancelJob() = %v, %v, want true", canceled, err)
		}
		if held, err := c.HoldsLease(ctx, job); err != nil || held {
			t.Errorf("HoldsLease() after the cancel = %v, %v, want false", held, err)
		}
		return ErrLeaseLost
	})

	if err := runOnce(t, w, "render"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("the run = %v, want ErrLeaseLost", err)
	}
	if jobExists(t, pool, id) {
		t.Error("the canceled job is still in the table, want it removed when its handler returned")
	}
	if givenUp.Load() != 0 {
		t.Errorf("give-ups = %d, want none for a canceled job", givenUp.Load())
	}
}

// A handler that returns ErrLeaseLost because another worker has the job
// changes nothing of that worker's run.
func TestAHandlerThatReturnsErrLeaseLostLeavesTheOtherRunsJobAlone(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	id, _, err := c.Enqueue(t.Context(), "render", nil)
	if err != nil {
		t.Fatal(err)
	}

	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("render", func(ctx context.Context, _ *Job) error {
		// Another worker takes the job while this run is on it.
		if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET lease_token = gen_random_uuid() WHERE id = $1", id); err != nil {
			t.Errorf("take the job: %v", err)
		}
		return ErrLeaseLost
	})

	if err := runOnce(t, w, "render"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("the run = %v, want ErrLeaseLost", err)
	}
	var status, lastError string
	if err := pool.QueryRow(t.Context(), "SELECT status, coalesce(last_error, '') FROM medusa_jobs WHERE id = $1", id).Scan(&status, &lastError); err != nil {
		t.Fatalf("read the job: %v", err)
	}
	if status != string(StateRunning) || lastError != "" {
		t.Errorf("the job = %s with last error %q, want still running for the other worker, with no error recorded", status, lastError)
	}
}

// The cancel is not lost when the worker is: whoever moves the job next
// removes it instead of running it again.
func TestACanceledJobIsNeverHandedBack(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	claimOne := func(key string, opts ...EnqueueOption) (*Job, int64) {
		t.Helper()
		id, _, err := c.Enqueue(ctx, "render", nil, append(opts, Unique(key))...)
		if err != nil {
			t.Fatal(err)
		}
		claimed, _, err := c.claim(ctx, DefaultQueue, 1, "w", time.Minute)
		if err != nil || len(claimed) != 1 || claimed[0].ID != id {
			t.Fatalf("claim() = %v, %v, want job %d", jobIDs(claimed), err, id)
		}
		if canceled, err := c.Cancel(ctx, key); err != nil || !canceled {
			t.Fatalf("Cancel() = %v, %v, want true", canceled, err)
		}
		return claimed[0], id
	}
	hook := func(context.Context, *Job, error) error {
		t.Error("the give-up hook ran for a canceled job")
		return nil
	}

	t.Run("its worker shuts down", func(t *testing.T) {
		job, id := claimOne("cancel:release")
		if owned, err := c.release(ctx, job, 0); err != nil || !owned {
			t.Fatalf("release() = %v, %v, want true", owned, err)
		}
		if jobExists(t, pool, id) {
			t.Error("the job is back in the queue, want it removed")
		}
	})

	t.Run("its run fails with attempts left", func(t *testing.T) {
		job, id := claimOne("cancel:fail")
		if owned, err := c.fail(ctx, job, errors.New("boom"), false, 0, hook); err != nil || !owned {
			t.Fatalf("fail() = %v, %v, want true", owned, err)
		}
		if jobExists(t, pool, id) {
			t.Error("the job is waiting for a retry, want it removed")
		}
	})

	t.Run("its run fails on its last attempt", func(t *testing.T) {
		job, id := claimOne("cancel:last", MaxAttempts(1))
		if _, err := c.fail(ctx, job, errors.New("boom"), false, 0, hook); err != nil {
			t.Fatal(err)
		}
		if jobExists(t, pool, id) {
			t.Error("the job is kept as failed, want it removed")
		}
	})

	t.Run("its worker dies", func(t *testing.T) {
		_, id := claimOne("cancel:reap")
		_, last := claimOne("cancel:reap-last", MaxAttempts(1))
		if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET lease_expires = now() - interval '1 second' WHERE id = ANY($1)", []int64{id, last}); err != nil {
			t.Fatal(err)
		}
		if requeued, givenUp, err := c.reap(ctx, []string{DefaultQueue}, hook); err != nil || requeued != 0 || givenUp != 0 {
			t.Fatalf("reap() = %d requeued, %d given up, %v, want neither", requeued, givenUp, err)
		}
		if jobExists(t, pool, id) || jobExists(t, pool, last) {
			t.Error("a canceled job survived the reaper, want both removed")
		}
	})

	t.Run("it finishes first", func(t *testing.T) {
		job, id := claimOne("cancel:late")
		// The run still has its lease, and may not write its result.
		if held, err := c.HoldsLease(ctx, job); err != nil || held {
			t.Errorf("HoldsLease() of a canceled run = %v, %v, want false", held, err)
		}
		if owned, err := c.succeed(ctx, job); err != nil || !owned {
			t.Fatalf("succeed() = %v, %v, want true", owned, err)
		}
		if row := readJob(t, pool, id); row.status != "succeeded" {
			t.Errorf("job = %+v, want succeeded: the work was done before the cancel was heard", row)
		}
	})
}

// Periodic counts its slots in UTC: a time zone on it would be ignored, and
// read as a promise it does not keep.
func TestAPeriodicJobRefusesATimeZone(t *testing.T) {
	t.Parallel()
	w := New(nil).Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 1})

	defer func() {
		if recover() == nil {
			t.Error("Periodic with TimeZone did not panic")
		}
	}()
	w.Periodic("report.daily", 24*time.Hour, nil, TimeZone(time.FixedZone("somewhere", 3600)))
}
