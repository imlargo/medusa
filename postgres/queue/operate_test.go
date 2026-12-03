package queue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestKindStatsCountsEachKindOfEachQueue(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	if stats, err := c.KindStats(ctx); err != nil || len(stats) != 0 {
		t.Fatalf("KindStats() of an empty queue = %+v, %v, want nothing", stats, err)
	}

	enqueue := func(kind string, opts ...EnqueueOption) int64 {
		t.Helper()
		id, _, err := c.Enqueue(ctx, kind, nil, opts...)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	enqueue("mail.send", In("mail"))
	enqueue("mail.send", In("mail"))
	enqueue("mail.send", In("mail"), After(time.Hour))
	enqueue("mail.digest", In("mail"))
	failed := enqueue("report.export")
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET status = 'failed', finished_at = now() WHERE id = $1", failed); err != nil {
		t.Fatal(err)
	}
	// A job that ended well is not anyone's to look at.
	done := enqueue("report.export")
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET status = 'succeeded', finished_at = now() WHERE id = $1", done); err != nil {
		t.Fatal(err)
	}

	got, err := c.KindStats(ctx)
	if err != nil {
		t.Fatalf("KindStats(): %v", err)
	}
	want := []KindStats{
		{Queue: DefaultQueue, Kind: "report.export", Failed: 1},
		{Queue: "mail", Kind: "mail.digest", Ready: 1},
		{Queue: "mail", Kind: "mail.send", Ready: 2, Scheduled: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("KindStats() = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("KindStats()[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestActiveListsTheJobsThatWaitOrRun(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	worker := fastWorker(c, Queues{"render": 1})
	worker.Handle("render", func(ctx context.Context, _ *Job) error {
		started <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	startWorker(t, worker)
	t.Cleanup(func() { close(release) })

	running, _, err := c.Enqueue(ctx, "render", map[string]int{"video": 1}, In("render"))
	if err != nil {
		t.Fatal(err)
	}
	<-started
	waiting, _, err := c.Enqueue(ctx, "mail.send", map[string]int{"user": 2}, After(time.Hour), MaxAttempts(5))
	if err != nil {
		t.Fatal(err)
	}
	ended, _, err := c.Enqueue(ctx, "mail.send", nil, After(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET status = 'failed', finished_at = now() WHERE id = $1", ended); err != nil {
		t.Fatal(err)
	}

	all, err := c.Active(ctx, ActiveFilter{})
	if err != nil {
		t.Fatalf("Active(): %v", err)
	}
	if len(all) != 2 || all[0].ID != waiting || all[1].ID != running {
		t.Fatalf("Active() = %+v, want the waiting job and then the running one, newest first", all)
	}

	if job := all[0]; job.State != StateQueued || job.Kind != "mail.send" || job.Queue != DefaultQueue || job.MaxAttempts != 5 ||
		string(job.Payload) != `{"user": 2}` || !job.StartedAt.IsZero() || job.EnqueuedAt.IsZero() || !job.ScheduledFor.After(time.Now().Add(30*time.Minute)) {
		t.Errorf("the waiting job = %+v", job)
	}
	if job := all[1]; job.State != StateRunning || job.Attempts != 1 || job.StartedAt.IsZero() || job.CancelRequested {
		t.Errorf("the running job = %+v", job)
	}

	for name, tt := range map[string]struct {
		filter ActiveFilter
		want   []int64
	}{
		"a state":            {ActiveFilter{State: StateRunning}, []int64{running}},
		"the other state":    {ActiveFilter{State: StateQueued}, []int64{waiting}},
		"a queue":            {ActiveFilter{Queue: "render"}, []int64{running}},
		"a kind":             {ActiveFilter{Kind: "mail.send"}, []int64{waiting}},
		"a page":             {ActiveFilter{Limit: 1}, []int64{waiting}},
		"the page after":     {ActiveFilter{Limit: 1, BeforeID: waiting}, []int64{running}},
		"a queue with none":  {ActiveFilter{Queue: "nothing"}, nil},
		"a kind in a queue":  {ActiveFilter{Queue: "render", Kind: "mail.send"}, nil},
		"before the oldest":  {ActiveFilter{BeforeID: running}, nil},
		"a kind and a state": {ActiveFilter{Kind: "render", State: StateRunning}, []int64{running}},
	} {
		jobs, err := c.Active(ctx, tt.filter)
		if err != nil {
			t.Errorf("Active() with %s: %v", name, err)
			continue
		}
		var ids []int64
		for _, job := range jobs {
			ids = append(ids, job.ID)
		}
		if len(ids) != len(tt.want) || (len(ids) > 0 && ids[0] != tt.want[0]) {
			t.Errorf("Active() with %s = %v, want %v", name, ids, tt.want)
		}
	}

	if _, err := c.Active(ctx, ActiveFilter{State: StateFailed}); err == nil {
		t.Error("Active() took the state of a job that ended")
	}

	// A running job that was asked to stop says so until its handler returns.
	if canceled, err := c.CancelJob(ctx, running); err != nil || !canceled {
		t.Fatalf("CancelJob() of a running job = %v, %v, want true", canceled, err)
	}
	marked, err := c.Active(ctx, ActiveFilter{State: StateRunning})
	if err != nil {
		t.Fatal(err)
	}
	// The handler hears at a renewal of its lease, seconds from now: the
	// job is still running here.
	if len(marked) != 1 || !marked[0].CancelRequested {
		t.Errorf("the running jobs after a cancel = %+v, want the one job with its cancel requested", marked)
	}
}

func TestCancelJobCancelsByID(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	// Waiting: removed at once, with no key needed.
	waiting, _, err := c.Enqueue(ctx, "mail.send", nil, After(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if canceled, err := c.CancelJob(ctx, waiting); err != nil || !canceled {
		t.Fatalf("CancelJob() of a waiting job = %v, %v, want true", canceled, err)
	}
	if jobExists(t, pool, waiting) {
		t.Error("the waiting job is still there after its cancel")
	}
	if canceled, err := c.CancelJob(ctx, waiting); err != nil || canceled {
		t.Errorf("CancelJob() of a job that is gone = %v, %v, want false", canceled, err)
	}

	// Running: its handler is told, and the job is removed when it returns.
	started := make(chan struct{}, 1)
	causes := make(chan error, 1)
	worker := fastWorker(c, Queues{DefaultQueue: 1}, WithLease(3*time.Second))
	worker.Handle("render", func(ctx context.Context, _ *Job) error {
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

	running, _, err := c.Enqueue(ctx, "render", nil)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if canceled, err := c.CancelJob(ctx, running); err != nil || !canceled {
		t.Fatalf("CancelJob() of a running job = %v, %v, want true", canceled, err)
	}
	select {
	case cause := <-causes:
		if !errors.Is(cause, ErrCanceled) {
			t.Errorf("the handler's context ended with %v, want ErrCanceled", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler was not stopped")
	}
	eventually(t, "the canceled job to be removed", func() bool { return !jobExists(t, pool, running) })

	// Ended: nothing to cancel.
	failed, _, err := c.Enqueue(ctx, "mail.send", nil, After(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET status = 'failed', finished_at = now() WHERE id = $1", failed); err != nil {
		t.Fatal(err)
	}
	if canceled, err := c.CancelJob(ctx, failed); err != nil || canceled {
		t.Errorf("CancelJob() of a failed job = %v, %v, want false", canceled, err)
	}
}

// The lists name the steps a job finished, in the order of their bytes
// whatever the collation of the database, and an empty list for a job
// without steps.
func TestTheListsNameTheStepsAJobFinished(t *testing.T) {
	t.Parallel()
	c, pool := newClient(t)
	ctx := t.Context()

	plain, _, err := c.Enqueue(ctx, "mail.send", nil, After(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	stepped, _, err := c.Enqueue(ctx, "video.render", nil, After(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE medusa_jobs SET steps = '{"download": 1, "Upload": {"key": "a"}, "encode": null}' WHERE id = $1`, stepped); err != nil {
		t.Fatal(err)
	}
	want := []string{"Upload", "download", "encode"}

	active, err := c.Active(ctx, ActiveFilter{})
	if err != nil || len(active) != 2 {
		t.Fatalf("Active() = %+v, %v, want the two jobs", active, err)
	}
	if !slices.Equal(active[0].Steps, want) || len(active[1].Steps) != 0 {
		t.Errorf("Active() steps = %v and %v, want %v and none", active[0].Steps, active[1].Steps, want)
	}

	if _, err := pool.Exec(ctx, "UPDATE medusa_jobs SET status = 'failed', finished_at = now() WHERE id IN ($1, $2)", plain, stepped); err != nil {
		t.Fatal(err)
	}
	failed, err := c.Failed(ctx, FailedFilter{})
	if err != nil || len(failed) != 2 {
		t.Fatalf("Failed() = %+v, %v, want the two jobs", failed, err)
	}
	if !slices.Equal(failed[0].Steps, want) || len(failed[1].Steps) != 0 {
		t.Errorf("Failed() steps = %v and %v, want %v and none", failed[0].Steps, failed[1].Steps, want)
	}
}
