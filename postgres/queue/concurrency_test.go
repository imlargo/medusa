package queue

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// claim is what a worker's loop does with a queue: it takes up to limit due
// jobs and admits the ones with a concurrency key. held is how many it
// handed back.
func (c *Client) claim(ctx context.Context, queue string, limit int, owner string, lease time.Duration) (run []*Job, held int, err error) {
	claimed, err := c.claimWith(ctx, claimDue, queue, limit, owner, lease)
	if err != nil {
		return nil, 0, err
	}
	return c.admit(ctx, claimed)
}

// keyed reads what the queue knows of a job's place among those of its key.
func keyed(t *testing.T, pool *pgxpool.Pool, id int64) (status string, attempts int, admitted bool) {
	t.Helper()
	err := pool.QueryRow(t.Context(), "SELECT status, attempts, admitted FROM medusa_jobs WHERE id = $1", id).Scan(&status, &attempts, &admitted)
	if err != nil {
		t.Fatalf("read job %d: %v", id, err)
	}
	return status, attempts, admitted
}

// Two workers with room for sixteen jobs between them, and a provider that
// takes three calls at a time.
func TestAtMostNJobsOfAKeyRunAtOnceAcrossWorkers(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)

	const (
		limit = 3
		jobs  = 40
	)
	var (
		running, most, done atomic.Int64
		broken              atomic.Bool
	)
	handler := func(context.Context, *Job) error {
		now := running.Add(1)
		for {
			seen := most.Load()
			if now <= seen || most.CompareAndSwap(seen, now) {
				break
			}
		}
		if now > limit {
			broken.Store(true)
		}
		time.Sleep(15 * time.Millisecond)
		running.Add(-1)
		done.Add(1)
		return nil
	}

	for range jobs {
		if _, _, err := c.Enqueue(t.Context(), "provider.call", struct{}{}, ConcurrencyKey("provider:acme", limit)); err != nil {
			t.Fatalf("Enqueue() = %v", err)
		}
	}
	for range 2 {
		w := fastWorker(c, Queues{DefaultQueue: 8})
		w.Handle("provider.call", handler)
		startWorker(t, w)
	}

	eventually(t, "every job of the key to run", func() bool { return done.Load() == jobs })
	if broken.Load() || most.Load() > limit {
		t.Errorf("%d jobs of the key ran at once, want at most %d", most.Load(), limit)
	}
	if most.Load() < 2 {
		t.Errorf("at most %d job of the key ran at once: the limit of %d was never used", most.Load(), limit)
	}
}

// The job that waits for its key holds no worker: the jobs behind it run.
func TestAJobHeldBackByItsKeyDoesNotBlockOthers(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	release := make(chan struct{})
	var started sync.Map
	record := func(_ context.Context, job *Job) error {
		started.Store(job.ID, true)
		return nil
	}

	first, _, err := c.Enqueue(ctx, "slow", struct{}{}, ConcurrencyKey("tenant:7", 1))
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := c.Enqueue(ctx, "quick", struct{}{}, ConcurrencyKey("tenant:7", 1))
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := c.Enqueue(ctx, "quick", struct{}{}, ConcurrencyKey("tenant:8", 1))
	if err != nil {
		t.Fatal(err)
	}
	free, _, err := c.Enqueue(ctx, "quick", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	w := fastWorker(c, Queues{DefaultQueue: 4})
	w.Handle("slow", func(ctx context.Context, job *Job) error {
		started.Store(job.ID, true)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	w.Handle("quick", record)
	startWorker(t, w)

	ran := func(id int64) bool { _, ok := started.Load(id); return ok }
	eventually(t, "the jobs that are not held back to run", func() bool { return ran(first) && ran(other) && ran(free) })

	// Several polls later the second job of the key still waits, with its
	// attempt unspent.
	time.Sleep(200 * time.Millisecond)
	if ran(second) {
		t.Fatal("a second job of the key ran while the first was running")
	}
	if status, attempts, _ := keyed(t, pool, second); status != "queued" || attempts != 0 {
		t.Errorf("the job held back is %s after %d attempts, want queued with none spent", status, attempts)
	}

	close(release)
	eventually(t, "the job held back to run once its key is free", func() bool { return ran(second) })
}

// One claim can take more jobs of a key than the key has places: the claim
// counts what ran before it, not what it takes. The admission sorts it out,
// and hands the rest back where they were.
func TestAClaimAdmitsAsManyJobsAsTheKeyHasPlaces(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	var ids []int64
	for range 5 {
		id, _, err := c.Enqueue(ctx, "provider.call", struct{}{}, ConcurrencyKey("provider:acme", 2))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	plain, _, err := c.Enqueue(ctx, "other", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	run, held, err := c.claim(ctx, DefaultQueue, 10, "w", time.Minute)
	if err != nil {
		t.Fatalf("claim() = %v", err)
	}
	if len(run) != 3 || held != 3 || run[0].ID != ids[0] || run[1].ID != ids[1] || run[2].ID != plain {
		t.Fatalf("claim() = %d jobs and %d held back, want the first two of the key and the job without one, and 3 held back", len(run), held)
	}
	for i, id := range ids {
		status, attempts, admitted := keyed(t, pool, id)
		if i < 2 && (status != "running" || attempts != 1 || !admitted) {
			t.Errorf("job %d of the key is %s, %d attempts, admitted %t, want running and admitted", i, status, attempts, admitted)
		}
		if i >= 2 && (status != "queued" || attempts != 0) {
			t.Errorf("job %d of the key is %s after %d attempts, want queued with none spent", i, status, attempts)
		}
	}

	// With the key full the claim does not touch its jobs.
	run, held, err = c.claim(ctx, DefaultQueue, 10, "w", time.Minute)
	if err != nil || len(run) != 0 || held != 0 {
		t.Fatalf("claim() with the key full = %d jobs, %d held back, %v, want none", len(run), held, err)
	}

	// One ends: the next in line takes its place, and only that one.
	first := &Job{ID: ids[0]}
	if err := pool.QueryRow(ctx, "SELECT lease_token::text FROM medusa_jobs WHERE id = $1", ids[0]).Scan(&first.LeaseToken); err != nil {
		t.Fatal(err)
	}
	if owned, err := c.succeed(ctx, first); err != nil || !owned {
		t.Fatalf("succeed() = %t, %v", owned, err)
	}
	run, held, err = c.claim(ctx, DefaultQueue, 10, "w", time.Minute)
	if err != nil || len(run) != 1 || run[0].ID != ids[2] || held != 2 {
		t.Fatalf("claim() after one ended = %d jobs, %d held back, %v, want the third job of the key and 2 held back", len(run), held, err)
	}
}

// Two workers that claim at the same moment both read the last place of a
// key as free. Each then asks for it under the key's lock: the second waits
// for the first to commit, and counts what the first admitted.
func TestAnAdmissionWaitsForTheOneBeforeItAndCountsWhatItAdmitted(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	for range 2 {
		if _, _, err := c.Enqueue(ctx, "provider.call", struct{}{}, ConcurrencyKey("provider:acme", 1)); err != nil {
			t.Fatal(err)
		}
	}
	// Both taken as the two claims would have taken them, before either
	// was admitted.
	claimed, err := c.claimWith(ctx, claimOfKind, "provider.call", 2, "w", time.Minute)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claimWith() = %d jobs, %v, want both", len(claimed), err)
	}
	mine, theirs := claimed[0], claimed[1]

	// The other worker is in the middle of its admission: it holds the lock.
	other, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := other.Exec(ctx, "SELECT pg_advisory_xact_lock($1::integer, hashtext($2))", concurrencyLocks, "provider:acme"); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		run  []*Job
		held int
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		run, held, err := c.admit(ctx, []*Job{mine})
		done <- outcome{run, held, err}
	}()

	eventually(t, "the admission to wait for the lock of the key", func() bool {
		var waiting int
		err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND classid::bigint = $1::bigint AND NOT granted
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, concurrencyLocks).Scan(&waiting)
		return err == nil && waiting == 1
	})
	select {
	case got := <-done:
		t.Fatalf("admit() = %+v before the other admission committed", got)
	default:
	}

	// The other worker admits its job and commits.
	if _, err := other.Exec(ctx, "UPDATE medusa_jobs SET admitted = true WHERE id = $1", theirs.ID); err != nil {
		t.Fatal(err)
	}
	if err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	got := <-done
	if got.err != nil || len(got.run) != 0 || got.held != 1 {
		t.Fatalf("admit() = %d jobs, %d held back, %v, want its job handed back: the key was full when it got the lock", len(got.run), got.held, got.err)
	}
	if status, attempts, _ := keyed(t, pool, mine.ID); status != "queued" || attempts != 0 {
		t.Errorf("the job handed back is %s after %d attempts, want queued with none spent", status, attempts)
	}
}

// A worker that froze in its admission keeps the lock. The others stop
// waiting, and their jobs go back where they were.
func TestAnAdmissionThatCannotGetTheLockHandsItsJobsBack(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	id, _, err := c.Enqueue(ctx, "provider.call", struct{}{}, ConcurrencyKey("provider:acme", 1))
	if err != nil {
		t.Fatal(err)
	}
	var due time.Time
	if err := pool.QueryRow(ctx, "SELECT scheduled_for FROM medusa_jobs WHERE id = $1", id).Scan(&due); err != nil {
		t.Fatal(err)
	}
	claimed, err := c.claimWith(ctx, claimDue, DefaultQueue, 1, "w", time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimWith() = %d jobs, %v", len(claimed), err)
	}

	frozen, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = frozen.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := frozen.Exec(ctx, "SELECT pg_advisory_xact_lock($1::integer, hashtext($2))", concurrencyLocks, "provider:acme"); err != nil {
		t.Fatal(err)
	}

	// The database ends the wait, well before the deadline of the admission.
	c.admitLockWait = 200 * time.Millisecond
	began := time.Now()
	run, held, err := c.admit(ctx, claimed)
	if err == nil || len(run) != 0 || held != 0 {
		t.Fatalf("admit() = %d jobs, %d held back, %v, want an error and nothing to run", len(run), held, err)
	}
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "55P03" {
		t.Errorf("admit() = %v, want the lock timeout of Postgres (55P03)", err)
	}
	if took := time.Since(began); took > writeTimeout/2 {
		t.Errorf("admit() gave up after %s: the lock timeout did not end the wait", took)
	}

	var (
		status   string
		attempts int
		dueNow   time.Time
	)
	if err := pool.QueryRow(ctx, "SELECT status, attempts, scheduled_for FROM medusa_jobs WHERE id = $1", id).Scan(&status, &attempts, &dueNow); err != nil {
		t.Fatal(err)
	}
	if status != "queued" || attempts != 0 || !dueNow.Equal(due) {
		t.Errorf("the job is %s after %d attempts, due %s, want queued, none spent and due when it was (%s)", status, attempts, dueNow, due)
	}
}

// A worker does not wait for its next poll when a job of a key ends on it:
// the place is taken at once.
func TestAPlaceThatFreesIsTakenWithoutWaitingForThePoll(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)

	var ran atomic.Int64
	w := c.Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 4}, WithPollInterval(time.Hour))
	w.Handle("provider.call", func(context.Context, *Job) error {
		ran.Add(1)
		return nil
	})
	for range 5 {
		if _, _, err := c.Enqueue(t.Context(), "provider.call", struct{}{}, ConcurrencyKey("provider:acme", 1)); err != nil {
			t.Fatal(err)
		}
	}
	startWorker(t, w)

	eventually(t, "the five jobs to run one after the other within one poll", func() bool { return ran.Load() == 5 })
}

// A place that frees in one queue is taken by a job of the key that waits
// in another queue of the worker, without waiting for that queue's poll.
func TestAPlaceThatFreesWakesTheOtherQueuesOfTheWorker(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)

	var ran atomic.Int64
	w := c.Worker(slog.New(slog.DiscardHandler), Queues{"mail": 2, "bulk": 2}, WithPollInterval(time.Hour))
	w.Handle("provider.call", func(context.Context, *Job) error {
		ran.Add(1)
		return nil
	})
	for _, queue := range []string{"mail", "bulk", "mail", "bulk"} {
		if _, _, err := c.Enqueue(t.Context(), "provider.call", struct{}{}, In(queue), ConcurrencyKey("provider:acme", 1)); err != nil {
			t.Fatal(err)
		}
	}
	startWorker(t, w)

	eventually(t, "the jobs of both queues to run within one poll", func() bool { return ran.Load() == 4 })
}

// The limit is of the key, whatever the queue.
func TestAKeyIsSharedByTheQueues(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)
	ctx := t.Context()

	for _, queue := range []string{"mail", "bulk"} {
		if _, _, err := c.Enqueue(ctx, "provider.call", struct{}{}, In(queue), ConcurrencyKey("provider:acme", 1)); err != nil {
			t.Fatal(err)
		}
	}

	if run, _, err := c.claim(ctx, "mail", 5, "w", time.Minute); err != nil || len(run) != 1 {
		t.Fatalf("claim(mail) = %d jobs, %v, want the job", len(run), err)
	}
	if run, held, err := c.claim(ctx, "bulk", 5, "w", time.Minute); err != nil || len(run) != 0 || held != 0 {
		t.Fatalf("claim(bulk) = %d jobs, %d held back, %v, want none while the key's place is taken in the other queue", len(run), held, err)
	}
}

// Each job is held by its own limit: with two values for one key, the
// smaller waits for the others.
func TestJobsOfAKeyWithDifferentLimits(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)
	ctx := t.Context()

	wide, _, err := c.Enqueue(ctx, "provider.call", struct{}{}, ConcurrencyKey("provider:acme", 2))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Enqueue(ctx, "provider.call", struct{}{}, ConcurrencyKey("provider:acme", 1)); err != nil {
		t.Fatal(err)
	}
	second, _, err := c.Enqueue(ctx, "provider.call", struct{}{}, ConcurrencyKey("provider:acme", 2))
	if err != nil {
		t.Fatal(err)
	}

	run, held, err := c.claim(ctx, DefaultQueue, 5, "w", time.Minute)
	if err != nil || len(run) != 2 || run[0].ID != wide || run[1].ID != second || held != 1 {
		t.Fatalf("claim() = %d jobs, %d held back, %v, want the two that allow two and the one that allows one held back", len(run), held, err)
	}
}

// A job canceled between its claim and its admission is not put back.
func TestAJobCanceledBeforeItIsAdmittedIsRemoved(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	var ids []int64
	for range 2 {
		id, _, err := c.Enqueue(ctx, "provider.call", struct{}{}, ConcurrencyKey("provider:acme", 1))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	claimed, err := c.claimWith(ctx, claimOfKind, "provider.call", 2, "w", time.Minute)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claimWith() = %d jobs, %v, want both", len(claimed), err)
	}
	if canceled, err := c.CancelJob(ctx, ids[1]); err != nil || !canceled {
		t.Fatalf("CancelJob() = %t, %v", canceled, err)
	}

	run, held, err := c.admit(ctx, claimed)
	if err != nil || len(run) != 1 || run[0].ID != ids[0] || held != 1 {
		t.Fatalf("admit() = %d jobs, %d held back, %v, want the first admitted", len(run), held, err)
	}
	var left int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_jobs WHERE id = $1", ids[1]).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Error("the canceled job went back to the queue")
	}
}

// A run that fails gives its place up, and its retry asks for one again.
func TestAFailedRunFreesItsPlace(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	var runs atomic.Int64
	w := c.Worker(slog.New(slog.DiscardHandler), Queues{DefaultQueue: 4},
		WithPollInterval(20*time.Millisecond), WithBackoff(func(int) time.Duration { return 0 }))
	w.Handle("provider.call", func(_ context.Context, job *Job) error {
		runs.Add(1)
		if job.Attempt == 1 {
			return errors.New("the provider is busy")
		}
		return nil
	})
	for range 6 {
		if _, _, err := c.Enqueue(t.Context(), "provider.call", struct{}{}, ConcurrencyKey("provider:acme", 1), MaxAttempts(5)); err != nil {
			t.Fatal(err)
		}
	}
	startWorker(t, w)

	eventually(t, "every job to succeed at its second run, with one place for all", func() bool {
		var succeeded int
		err := pool.QueryRow(t.Context(), "SELECT count(*) FROM medusa_jobs WHERE status = 'succeeded' AND attempts = 2").Scan(&succeeded)
		return err == nil && succeeded == 6
	})
	if runs.Load() != 12 {
		t.Errorf("%d runs, want 12: two per job", runs.Load())
	}
}

func TestAConcurrencyKeyNeedsANameAndAPlace(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)

	for name, opt := range map[string]EnqueueOption{
		"no key":      ConcurrencyKey("", 2),
		"no place":    ConcurrencyKey("provider:acme", 0),
		"minus place": ConcurrencyKey("provider:acme", -1),
	} {
		_, enqueued, err := c.Enqueue(t.Context(), "provider.call", struct{}{}, opt)
		if err == nil || enqueued || !strings.Contains(err.Error(), "concurrency key") {
			t.Errorf("Enqueue() with %s = %t, %v, want an error about the concurrency key", name, enqueued, err)
		}
	}
}

// A kind declares its limit once, and an enqueue can still name another
// key, such as the tenant of its payload.
func TestAKindDeclaresItsConcurrency(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	kind := Kind[receipt]{Name: "orders.receipt", Concurrency: Concurrency{Key: "mail", Limit: 4}}

	declared, _, err := kind.Enqueue(ctx, c, receipt{OrderID: 1})
	if err != nil {
		t.Fatal(err)
	}
	overridden, _, err := kind.Enqueue(ctx, c, receipt{OrderID: 2}, ConcurrencyKey("tenant:7", 1))
	if err != nil {
		t.Fatal(err)
	}

	for id, want := range map[int64]Concurrency{declared: {Key: "mail", Limit: 4}, overridden: {Key: "tenant:7", Limit: 1}} {
		var got Concurrency
		if err := pool.QueryRow(ctx, "SELECT concurrency_key, concurrency_limit FROM medusa_jobs WHERE id = $1", id).Scan(&got.Key, &got.Limit); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("job %d has %+v, want %+v", id, got, want)
		}
	}
}
