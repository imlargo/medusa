package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestCheckReportsEveryResultInRegistrationOrder(t *testing.T) {
	svc := New(time.Second)
	svc.Register("database", func(context.Context) error { return nil })
	svc.Register("redis", func(context.Context) error { return errors.New("connection refused") })

	report := svc.Check(t.Context())

	if report.Status != StatusUnhealthy {
		t.Errorf("status = %q, want %q", report.Status, StatusUnhealthy)
	}

	want := []Result{
		{Name: "database", Status: StatusHealthy},
		{Name: "redis", Status: StatusUnhealthy},
	}
	if len(report.Checks) != len(want) {
		t.Fatalf("checks = %v, want %v", report.Checks, want)
	}
	for i := range want {
		got := report.Checks[i]
		if got.Name != want[i].Name || got.Status != want[i].Status {
			t.Errorf("checks[%d] = %+v, want %+v", i, got, want[i])
		}
	}
	if err := report.Checks[1].Err; err == nil || err.Error() != "connection refused" {
		t.Errorf("checks[1].Err = %v, want the check's error kept for the caller", err)
	}
}

func TestCheckBoundsTheRoundWithTheTimeout(t *testing.T) {
	svc := New(20 * time.Millisecond)
	svc.Register("slow", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})

	if report := svc.Check(t.Context()); report.Status != StatusUnhealthy {
		t.Errorf("status = %q, want %q for a check past the timeout", report.Status, StatusUnhealthy)
	}
}

func TestReadyReplies503WhenACheckFails(t *testing.T) {
	gin.SetMode(gin.TestMode)

	svc := New(time.Second)
	svc.Register("database", func(context.Context) error { return errors.New("dial tcp db.internal:5432: refused") })

	router := gin.New()
	router.GET("/ready", NewHandler(svc).Ready)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("Retry-After is missing, want the prober told when to retry")
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if body["status"] != StatusUnhealthy {
		t.Errorf("status = %v, want %q", body["status"], StatusUnhealthy)
	}
	// /ready is public: a driver error names internal hosts.
	if strings.Contains(rec.Body.String(), "db.internal") {
		t.Errorf("body = %s, want the check's error kept out of it", rec.Body)
	}
}

// A draining instance must leave rotation even though its dependencies are
// fine, and Drain must hold shutdown back for the delay.
func TestDrainTakesTheInstanceOutOfRotation(t *testing.T) {
	svc := New(time.Second)
	svc.Register("database", func(context.Context) error { return nil })

	start := time.Now()
	if err := svc.Drain(t.Context(), 50*time.Millisecond); err != nil {
		t.Fatalf("Drain() = %v", err)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Errorf("Drain returned after %s, want it to wait the delay", elapsed)
	}

	report := svc.Check(t.Context())
	if report.Status != StatusUnhealthy || !report.Draining {
		t.Errorf("Check() = %+v, want unhealthy and draining", report)
	}
}

func TestDrainStopsWaitingWhenTheContextEnds(t *testing.T) {
	svc := New(time.Second)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	start := time.Now()
	_ = svc.Drain(ctx, time.Minute)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Drain waited %s with a canceled context, want it to return", elapsed)
	}
}

// A check that starts failing keeps the instance ready for the grace, and
// takes it out only if it failed at every probe for that long. The first
// probe at which it passes makes it healthy again.
func TestWithGraceReadinessRidesOverABlip(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	var database error

	svc := New(time.Second, WithGrace(15*time.Second))
	svc.now = func() time.Time { return now }
	svc.Register("database", func(context.Context) error { return database })
	svc.Register("redis", func(context.Context) error { return nil })

	probe := func(after time.Duration) Report {
		now = now.Add(after)
		return svc.Check(t.Context())
	}
	expect := func(report Report, status, check string) {
		t.Helper()
		if report.Status != status || report.Checks[0].Status != check || report.Checks[1].Status != StatusHealthy {
			t.Fatalf("report = %+v, want %s with the database %s and redis healthy", report, status, check)
		}
	}

	expect(probe(0), StatusHealthy, StatusHealthy)

	database = errors.New("connection refused")
	first := probe(5 * time.Second)
	expect(first, StatusHealthy, StatusDegraded)
	if first.Checks[0].Err == nil {
		t.Error("a degraded check lost its error: the log would not say why")
	}
	expect(probe(5*time.Second), StatusHealthy, StatusDegraded)
	expect(probe(5*time.Second), StatusHealthy, StatusDegraded)
	// Fifteen seconds after it was first seen failing.
	expect(probe(5*time.Second), StatusUnhealthy, StatusUnhealthy)
	expect(probe(5*time.Second), StatusUnhealthy, StatusUnhealthy)

	// Back at the first success, and the next failure has a grace again.
	database = nil
	expect(probe(5*time.Second), StatusHealthy, StatusHealthy)
	database = errors.New("connection refused")
	expect(probe(time.Hour), StatusHealthy, StatusDegraded)
	expect(probe(14*time.Second), StatusHealthy, StatusDegraded)
	expect(probe(time.Second), StatusUnhealthy, StatusUnhealthy)
}

func TestWithoutGraceOneFailureIsUnhealthy(t *testing.T) {
	svc := New(time.Second)
	svc.Register("database", func(context.Context) error { return errors.New("connection refused") })

	if report := svc.Check(t.Context()); report.Status != StatusUnhealthy || report.Checks[0].Status != StatusUnhealthy {
		t.Errorf("report = %+v, want unhealthy at the first failure", report)
	}
}

// The grace is for dependencies. An instance that is shutting down is out
// at once.
func TestGraceDoesNotDelayADrain(t *testing.T) {
	svc := New(time.Second, WithGrace(time.Hour))
	svc.Register("database", func(context.Context) error { return nil })

	if err := svc.Drain(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if report := svc.Check(t.Context()); report.Status != StatusUnhealthy || !report.Draining {
		t.Errorf("report = %+v, want unhealthy and draining", report)
	}
}

// The grace is for what worked before. An instance that starts with a
// dependency it cannot reach is unready from the first probe, so a rollout
// does not count it in.
func TestACheckThatNeverPassedHasNoGrace(t *testing.T) {
	svc := New(time.Second, WithGrace(time.Hour))
	svc.Register("database", func(context.Context) error { return errors.New("no such host") })

	for range 2 {
		if report := svc.Check(t.Context()); report.Status != StatusUnhealthy || report.Checks[0].Status != StatusUnhealthy {
			t.Fatalf("report = %+v, want unhealthy: the check never passed", report)
		}
	}
}

// A check that hangs is a failure like any other: degraded within the
// grace, unhealthy after it.
func TestGraceCoversACheckThatTimesOut(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	hang := false

	svc := New(20*time.Millisecond, WithGrace(15*time.Second))
	svc.now = func() time.Time { return now }
	svc.Register("database", func(ctx context.Context) error {
		if !hang {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	})

	svc.Check(t.Context())
	hang = true
	if report := svc.Check(t.Context()); report.Status != StatusHealthy || report.Checks[0].Status != StatusDegraded {
		t.Errorf("report = %+v, want healthy with the check degraded", report)
	}
	now = now.Add(15 * time.Second)
	if report := svc.Check(t.Context()); report.Status != StatusUnhealthy {
		t.Errorf("report = %+v, want unhealthy after the grace", report)
	}
}

// A prober that hung up cancels every check. That is not a failure of the
// dependency: it starts no clock.
func TestAProbeThatWasCanceledStartsNoClock(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	var database error

	svc := New(time.Second, WithGrace(15*time.Second))
	svc.now = func() time.Time { return now }
	svc.Register("database", func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return database
	})
	svc.Check(t.Context())

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	svc.Check(gone)

	// Had the canceled probe started the clock, this failure would be
	// twenty seconds old and past its grace.
	now = now.Add(20 * time.Second)
	database = errors.New("connection refused")
	if report := svc.Check(t.Context()); report.Status != StatusHealthy || report.Checks[0].Status != StatusDegraded {
		t.Errorf("report = %+v, want the grace to start at the first real failure", report)
	}
}

// Probes come from several places at once: the load balancer, the
// orchestrator, the admin listener.
func TestGraceUnderConcurrentProbes(t *testing.T) {
	var failing atomic.Bool
	svc := New(time.Second, WithGrace(time.Hour))
	svc.Register("database", func(context.Context) error {
		if failing.Load() {
			return errors.New("connection refused")
		}
		return nil
	})
	svc.Check(t.Context())
	failing.Store(true)

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				if report := svc.Check(t.Context()); report.Status != StatusHealthy || report.Checks[0].Status != StatusDegraded {
					t.Errorf("report = %+v, want healthy with the check degraded", report)
					return
				}
			}
		})
	}
	wg.Wait()
}

// The Gin handler answers 200 for a degraded check, with the status in the
// body and nothing that tells the prober to back off.
func TestReadyStaysOKWhileACheckIsDegraded(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var database error
	svc := New(time.Second, WithGrace(time.Hour))
	svc.Register("database", func(context.Context) error { return database })
	svc.Check(t.Context())
	database = errors.New("dial tcp db.internal:5432: refused")

	router := gin.New()
	router.GET("/ready", NewHandler(svc).Ready)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))

	if rec.Code != http.StatusOK || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("GET /ready = %d, Retry-After %q, want 200 and none", rec.Code, rec.Header().Get("Retry-After"))
	}
	if !strings.Contains(rec.Body.String(), `"status":"degraded"`) || strings.Contains(rec.Body.String(), "db.internal") {
		t.Errorf("body = %s, want the check degraded and its error kept out", rec.Body)
	}
}
