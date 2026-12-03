package queue

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres"
)

// runOnce runs the next waiting job of kind in this goroutine, as
// queuetest.RunNext does, and returns its handler's error.
func runOnce(t *testing.T, w *Worker, kind string) error {
	t.Helper()
	run, err := w.runNext(t.Context(), kind)
	if err != nil {
		t.Fatalf("run the next %s job: %v", kind, err)
	}
	if !run.Ran {
		t.Fatalf("no %s job is waiting to run", kind)
	}
	return run.HandlerErr
}

func storedSteps(t *testing.T, pool *pgxpool.Pool, id int64) string {
	t.Helper()
	var steps string
	if err := pool.QueryRow(t.Context(), "SELECT steps::text FROM medusa_jobs WHERE id = $1", id).Scan(&steps); err != nil {
		t.Fatalf("read the steps of job %d: %v", id, err)
	}
	return steps
}

func TestAStepThatFinishedIsSkippedWhenTheJobRunsAgain(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	var ran []string
	failEncode := true
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("render", func(ctx context.Context, _ *Job) error {
		step := func(name string, fail bool) error {
			return Step(ctx, name, func(context.Context) error {
				ran = append(ran, name)
				if fail {
					return errors.New("the encoder crashed")
				}
				return nil
			})
		}
		if err := step("download", false); err != nil {
			return err
		}
		if err := step("encode", failEncode); err != nil {
			return err
		}
		return step("publish", false)
	})

	id, _, err := c.Enqueue(t.Context(), "render", nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := runOnce(t, w, "render"); err == nil || err.Error() != "the encoder crashed" {
		t.Fatalf("the first run = %v, want the error of its step, as it was returned", err)
	}
	if got := storedSteps(t, pool, id); got != `{"download": {}}` {
		t.Errorf("the steps after the first run = %s, want only the one that finished", got)
	}

	failEncode = false
	if err := runOnce(t, w, "render"); err != nil {
		t.Fatalf("the second run = %v, want nil", err)
	}
	if got, want := strings.Join(ran, " "), "download encode encode publish"; got != want {
		t.Errorf("the steps that ran = %q, want %q: download once, encode again", got, want)
	}
	if row := readJob(t, pool, id); row.status != "succeeded" || row.attempts != 2 {
		t.Errorf("the job = %+v, want succeeded at its second attempt", row)
	}
}

func TestAStepRunsOnceWithinARunToo(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t)

	calls := 0
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("render", func(ctx context.Context, _ *Job) error {
		for range 2 {
			if err := Step(ctx, "once", func(context.Context) error { calls++; return nil }); err != nil {
				return err
			}
		}
		return nil
	})
	if _, _, err := c.Enqueue(t.Context(), "render", nil); err != nil {
		t.Fatal(err)
	}
	if err := runOnce(t, w, "render"); err != nil || calls != 1 {
		t.Errorf("the run = %v with %d calls, want nil and one call", err, calls)
	}
}

type upload struct {
	Key   string `json:"key"`
	Bytes int64  `json:"bytes"`
	// Local is not stored: no run gets it back, the one that made it either.
	Local string `json:"-"`
}

func TestStepValueGivesALaterRunWhatTheStepMade(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	uploads := 0
	var published []upload
	failPublish := true
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("render", func(ctx context.Context, _ *Job) error {
		made, err := StepValue(ctx, "upload", func(context.Context) (upload, error) {
			uploads++
			return upload{Key: fmt.Sprintf("renders/%d.mp4", uploads), Bytes: 1 << 20, Local: "/tmp/render"}, nil
		})
		if err != nil {
			return err
		}
		if made.Local != "" {
			return fmt.Errorf("the step returned %+v, with a field JSON does not keep", made)
		}
		return Step(ctx, "publish", func(context.Context) error {
			if failPublish {
				return errors.New("the feed is down")
			}
			published = append(published, made)
			return nil
		})
	})

	id, _, err := c.Enqueue(t.Context(), "render", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := runOnce(t, w, "render"); err == nil || err.Error() != "the feed is down" {
		t.Fatalf("the first run = %v, want the error of its second step", err)
	}
	if got := storedSteps(t, pool, id); got != `{"upload": {"key": "renders/1.mp4", "bytes": 1048576}}` {
		t.Errorf("the steps after the first run = %s", got)
	}

	failPublish = false
	if err := runOnce(t, w, "render"); err != nil {
		t.Fatalf("the second run = %v, want nil", err)
	}
	want := upload{Key: "renders/1.mp4", Bytes: 1 << 20}
	if uploads != 1 || len(published) != 1 || published[0] != want {
		t.Errorf("uploads = %d, published = %+v, want one upload and that one published", uploads, published)
	}
}

// The run that lost the job to another worker finishes its step late. It
// cannot record it, and the run that has the job does not see it done.
func TestAStepIsNotRecordedByARunThatLostItsLease(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	id, _, err := c.Enqueue(t.Context(), "render", nil)
	if err != nil {
		t.Fatal(err)
	}

	var stepErr error
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("render", func(ctx context.Context, _ *Job) error {
		stepErr = Step(ctx, "encode", func(ctx context.Context) error {
			// Another worker takes the job while the step runs.
			_, err := pool.Exec(ctx, "UPDATE medusa_jobs SET lease_token = gen_random_uuid() WHERE id = $1", id)
			return err
		})
		return stepErr
	})

	if err := runOnce(t, w, "render"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("the run = %v, want ErrLeaseLost", err)
	}
	if !errors.Is(stepErr, ErrLeaseLost) || !strings.Contains(stepErr.Error(), `"encode"`) {
		t.Errorf("Step() = %v, want ErrLeaseLost with the name of the step", stepErr)
	}
	if got := storedSteps(t, pool, id); got != `{}` {
		t.Errorf("the steps = %s, want none recorded by the run without the lease", got)
	}
}

// A step inside a transaction is recorded with what it wrote, or not at all.
func TestAStepInATransactionIsRecordedWithIt(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	if _, err := pool.Exec(ctx, "CREATE TABLE charges (job bigint PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	charges := func() int {
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM charges").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	failAfter := true
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("bill", func(ctx context.Context, job *Job) error {
		return postgres.Transact(ctx, pool, func(ctx context.Context) error {
			err := Step(ctx, "charge", func(ctx context.Context) error {
				_, err := postgres.ConnFrom(ctx, pool).Exec(ctx, "INSERT INTO charges (job) VALUES ($1)", job.ID)
				return err
			})
			if err != nil {
				return err
			}
			if failAfter {
				return errors.New("the transaction is rolled back")
			}
			return nil
		})
	})

	id, _, err := c.Enqueue(ctx, "bill", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := runOnce(t, w, "bill"); err == nil {
		t.Fatal("the first run succeeded, want its error")
	}
	if got := storedSteps(t, pool, id); got != `{}` || charges() != 0 {
		t.Fatalf("after the rollback: steps = %s, charges = %d, want neither", got, charges())
	}

	failAfter = false
	if err := runOnce(t, w, "bill"); err != nil {
		t.Fatalf("the second run = %v, want nil", err)
	}
	if got := storedSteps(t, pool, id); got != `{"charge": {}}` || charges() != 1 {
		t.Errorf("after the commit: steps = %s, charges = %d, want the step and its one charge", got, charges())
	}
}

func TestRetryKeepsTheStepsOfAFailedJob(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	downloads := 0
	fail := true
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("render", func(ctx context.Context, _ *Job) error {
		if err := Step(ctx, "download", func(context.Context) error { downloads++; return nil }); err != nil {
			return err
		}
		if fail {
			return errors.New("the encoder crashed")
		}
		return nil
	})

	id, _, err := c.Enqueue(t.Context(), "render", nil, MaxAttempts(1))
	if err != nil {
		t.Fatal(err)
	}
	if err := runOnce(t, w, "render"); err == nil {
		t.Fatal("the run succeeded, want its error")
	}
	if row := readJob(t, pool, id); row.status != "failed" {
		t.Fatalf("the job = %+v, want failed", row)
	}

	fail = false
	if retried, err := c.Retry(t.Context(), id); err != nil || !retried {
		t.Fatalf("Retry() = %v, %v, want true", retried, err)
	}
	fail = true
	if err := runOnce(t, w, "render"); err == nil || downloads != 1 {
		t.Fatalf("the retried run = %v with %d downloads, want its error and the one download of before", err, downloads)
	}

	// From the start: the steps are forgotten with the failure.
	fail = false
	if retried, err := c.RetryFromStart(t.Context(), id); err != nil || !retried {
		t.Fatalf("RetryFromStart() = %v, %v, want true", retried, err)
	}
	if got := storedSteps(t, pool, id); got != `{}` {
		t.Errorf("the steps after RetryFromStart = %s, want none", got)
	}
	if err := runOnce(t, w, "render"); err != nil || downloads != 2 {
		t.Errorf("the run from the start = %v with %d downloads, want nil and a second download", err, downloads)
	}
	if retried, err := c.RetryFromStart(t.Context(), id); err != nil || retried {
		t.Errorf("RetryFromStart() of a job that succeeded = %v, %v, want false", retried, err)
	}
}

func TestWhatAStepRefuses(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	never := func(context.Context) error { return errors.New("the step ran") }
	if err := Step(t.Context(), "encode", never); !errors.Is(err, ErrStepOutsideJob) {
		t.Errorf("Step() outside a job = %v, want ErrStepOutsideJob", err)
	}

	var (
		noName, tooLarge, unreadable, ignored error
		reread                                int
	)
	w := fastWorker(c, Queues{DefaultQueue: 1},
		// The application replaces the context with one of its own making:
		// the steps are still there.
		WithJobContext(func(context.Context, *Job) context.Context {
			return context.WithValue(context.Background(), receipt{}, "the application's own")
		}),
	)
	w.Handle("render", func(ctx context.Context, _ *Job) error {
		noName = Step(ctx, "", never)
		_, tooLarge = StepValue(ctx, "large", func(context.Context) (string, error) {
			return strings.Repeat("x", maxStepValue), nil
		})
		// What an earlier build stored under this name is not a number: the
		// step is not done for this build, and runs.
		reread, unreadable = StepValue(ctx, "old", func(context.Context) (int, error) { return 7, nil })
		// A step that only needs to know it finished does not read the value.
		ignored = Step(ctx, "old-text", never)
		return nil
	})

	id, _, err := c.Enqueue(t.Context(), "render", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE medusa_jobs SET steps = '{"old": "text", "old-text": "text"}' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := runOnce(t, w, "render"); err != nil {
		t.Fatal(err)
	}

	for name, err := range map[string]error{"a step without a name": noName, "a value over the limit": tooLarge} {
		if err == nil || !IsPermanent(err) || strings.Contains(err.Error(), "the step ran") {
			t.Errorf("%s = %v, want a permanent error of the queue", name, err)
		}
	}
	if unreadable != nil || reread != 7 {
		t.Errorf("a step whose stored value is of another type = %d, %v, want it run again", reread, unreadable)
	}
	if ignored != nil {
		t.Errorf("Step() over a stored value it does not read = %v, want nil", ignored)
	}
	if got := storedSteps(t, pool, id); got != `{"old": 7, "old-text": "text"}` {
		t.Errorf("the steps = %s, want the one that ran again and nothing from those refused", got)
	}
}

// A transaction that rolls back takes the record of its step with it, in
// the database and for the run: the step runs again when the handler tries
// the transaction again.
func TestAStepOfARolledBackTransactionRunsAgainInTheSameRun(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	calls := 0
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("bill", func(ctx context.Context, _ *Job) error {
		charge := func(fail bool) error {
			return postgres.Transact(ctx, pool, func(ctx context.Context) error {
				if err := Step(ctx, "charge", func(context.Context) error { calls++; return nil }); err != nil {
					return err
				}
				if fail {
					return errors.New("the transaction is rolled back")
				}
				return nil
			})
		}
		if err := charge(true); err == nil {
			return errors.New("the first transaction committed")
		}
		return charge(false)
	})

	id, _, err := c.Enqueue(t.Context(), "bill", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := runOnce(t, w, "bill"); err != nil {
		t.Fatalf("the run = %v, want nil", err)
	}
	if calls != 2 {
		t.Errorf("the step ran %d times, want 2: its first record was rolled back", calls)
	}
	if got := storedSteps(t, pool, id); got != `{"charge": {}}` {
		t.Errorf("the steps = %s, want the step of the transaction that committed", got)
	}
}

// The handler's timeout passes while a step works. The step finished, so it
// is recorded; the run ends there, and the next one does not repeat it.
func TestAStepThatFinishesAfterTheRunWasStoppedIsRecorded(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	var encodes, publishes int
	slow := true
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("render", func(ctx context.Context, _ *Job) error {
		err := Step(ctx, "encode", func(ctx context.Context) error {
			encodes++
			if slow {
				// Longer than the timeout, and deaf to it.
				<-ctx.Done()
			}
			return nil
		})
		if err != nil {
			return err
		}
		return Step(ctx, "publish", func(context.Context) error { publishes++; return nil })
	}, Timeout(50*time.Millisecond))

	id, _, err := c.Enqueue(t.Context(), "render", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := runOnce(t, w, "render"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the first run = %v, want the timeout", err)
	}
	if got := storedSteps(t, pool, id); got != `{"encode": {}}` || publishes != 0 {
		t.Fatalf("after the timeout: steps = %s, publishes = %d, want the step that finished and no step started after", got, publishes)
	}

	slow = false
	if err := runOnce(t, w, "render"); err != nil {
		t.Fatalf("the second run = %v, want nil", err)
	}
	if encodes != 1 || publishes != 1 {
		t.Errorf("encodes = %d, publishes = %d, want one of each", encodes, publishes)
	}
}

// A job that goes back to the queue without failing, released by a worker
// that stops or requeued by the reaper after its worker died, keeps its
// steps.
func TestStepsSurviveAReleaseAndAReap(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	id, _, err := c.Enqueue(ctx, "render", nil)
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *Job {
		t.Helper()
		claimed, err := c.claim(ctx, DefaultQueue, 1, "a-worker", time.Minute)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim() = %v, %v, want the job", claimed, err)
		}
		return claimed[0]
	}

	job := claim()
	if owned, err := c.recordStep(ctx, job, "download", []byte(`{}`)); err != nil || !owned {
		t.Fatalf("recordStep() = %v, %v, want true", owned, err)
	}
	if released, err := c.release(ctx, job, 0); err != nil || !released {
		t.Fatalf("release() = %v, %v, want true", released, err)
	}

	job = claim()
	if _, done := job.steps["download"]; !done || len(job.steps) != 1 {
		t.Fatalf("the steps of the released job = %v, want the one it finished", job.steps)
	}
	if owned, err := c.recordStep(ctx, job, "encode", []byte(`{}`)); err != nil || !owned {
		t.Fatalf("recordStep() = %v, %v, want true", owned, err)
	}
	// Its worker dies: the lease runs out and the reaper puts the job back.
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET lease_expires = now() - interval '1 second' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	if requeued, _, err := c.reap(ctx, []string{DefaultQueue}, nil); err != nil || requeued != 1 {
		t.Fatalf("reap() requeued %d, %v, want 1", requeued, err)
	}

	job = claim()
	if len(job.steps) != 2 {
		t.Errorf("the steps of the reaped job = %v, want both", job.steps)
	}
}

// Steps with different names from several goroutines of one handler are
// all recorded: one record does not overwrite another.
func TestStepsOfSeveralGoroutinesAreAllRecorded(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)

	const pages = 8
	w := fastWorker(c, Queues{DefaultQueue: 1})
	w.Handle("render", func(ctx context.Context, _ *Job) error {
		errs := make(chan error, pages)
		for page := range pages {
			go func() {
				errs <- Step(ctx, fmt.Sprintf("page-%d", page), func(context.Context) error { return nil })
			}()
		}
		for range pages {
			if err := <-errs; err != nil {
				return err
			}
		}
		return nil
	})

	id, _, err := c.Enqueue(t.Context(), "render", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := runOnce(t, w, "render"); err != nil {
		t.Fatalf("the run = %v, want nil", err)
	}
	var recorded int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM jsonb_object_keys((SELECT steps FROM medusa_jobs WHERE id = $1))", id).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded != pages {
		t.Errorf("%d steps recorded, want %d", recorded, pages)
	}
}
