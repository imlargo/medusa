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

	"github.com/jackc/pgx/v5/pgxpool"
)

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
// key as free. Each then asks for it under the key's lock, and one gets it.
func TestTwoClaimsOfTheLastPlaceAdmitOne(t *testing.T) {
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

	var (
		wg      sync.WaitGroup
		ran     atomic.Int64
		handed  atomic.Int64
		failure atomic.Value
	)
	for _, job := range claimed {
		wg.Go(func() {
			run, held, err := c.admit(ctx, []*Job{job})
			if err != nil {
				failure.Store(err)
			}
			ran.Add(int64(len(run)))
			handed.Add(int64(held))
		})
	}
	wg.Wait()

	if err, _ := failure.Load().(error); err != nil {
		t.Fatalf("admit() = %v", err)
	}
	if ran.Load() != 1 || handed.Load() != 1 {
		t.Fatalf("%d admitted and %d handed back, want one of each", ran.Load(), handed.Load())
	}
	var running, queued int
	if err := pool.QueryRow(ctx, "SELECT count(*) FILTER (WHERE status = 'running' AND admitted), count(*) FILTER (WHERE status = 'queued') FROM medusa_jobs").Scan(&running, &queued); err != nil {
		t.Fatal(err)
	}
	if running != 1 || queued != 1 {
		t.Errorf("%d running and %d queued, want one of each", running, queued)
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

// A job whose run ended any way at all gives its place up, and a retried
// one asks for a place again.
func TestAPlaceIsFreedHoweverTheRunEnds(t *testing.T) {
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
