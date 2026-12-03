package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/admin"
	"github.com/imlargo/medusa/health"
)

func get(t *testing.T, handler http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	return recorder
}

func TestWithNoOptionsOnlyHealthIsServed(t *testing.T) {
	t.Parallel()
	mux := admin.New(slog.New(slog.DiscardHandler))

	got := get(t, mux, "/health")
	if got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"status":"healthy"}` {
		t.Errorf("GET /health = %d %s, want 200 healthy", got.Code, got.Body)
	}
	for _, path := range []string{"/ready", "/metrics", "/debug/pprof/", "/debug/pprof/heap", "/"} {
		if got := get(t, mux, path); got.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404: nothing asked for it", path, got.Code)
		}
	}
}

func TestReadyReportsTheChecksAndLogsWhyOneFailed(t *testing.T) {
	t.Parallel()
	var database error
	checks := health.New(time.Second)
	checks.Register("database", func(context.Context) error { return database })

	logs := &bytes.Buffer{}
	mux := admin.New(slog.New(slog.NewTextHandler(logs, nil)), admin.WithHealth(checks))

	got := get(t, mux, "/ready")
	if got.Code != http.StatusOK || logs.Len() != 0 {
		t.Fatalf("GET /ready = %d %s, logs %q, want 200 and no log", got.Code, got.Body, logs)
	}

	database = errors.New("dial tcp 10.0.0.7:5432: connection refused")
	got = get(t, mux, "/ready")
	var report health.Report
	if err := json.Unmarshal(got.Body.Bytes(), &report); err != nil {
		t.Fatalf("GET /ready answered %q: %v", got.Body, err)
	}
	if got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") != "10" ||
		report.Status != health.StatusUnhealthy || len(report.Checks) != 1 || report.Checks[0].Name != "database" {
		t.Errorf("GET /ready = %d, Retry-After %q, %+v, want 503 that names the check", got.Code, got.Header().Get("Retry-After"), report)
	}
	if strings.Contains(got.Body.String(), "10.0.0.7") {
		t.Errorf("GET /ready shows the cause to the prober: %s", got.Body)
	}
	if !strings.Contains(logs.String(), "10.0.0.7") || !strings.Contains(logs.String(), "check=database") {
		t.Errorf("the cause is not in the log: %s", logs)
	}
	get(t, mux, "/ready")
	if n := strings.Count(logs.String(), "health check failed"); n != 1 {
		t.Errorf("two probes of one failure logged %d lines, want one", n)
	}

	// Draining: unready on purpose, with no check run.
	database = nil
	if err := checks.Drain(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if got := get(t, mux, "/ready"); got.Code != http.StatusServiceUnavailable || !strings.Contains(got.Body.String(), `"draining":true`) {
		t.Errorf("GET /ready while draining = %d %s, want 503 draining", got.Code, got.Body)
	}
	// The process still runs.
	if got := get(t, mux, "/health"); got.Code != http.StatusOK {
		t.Errorf("GET /health while draining = %d, want 200", got.Code)
	}
}

// A check that worked and fails within its grace leaves the instance ready.
// Each change is logged once, however often the prober asks.
func TestReadyLogsAChangeOnceAndStaysReadyWhileDegraded(t *testing.T) {
	t.Parallel()
	var database error
	checks := health.New(time.Second, health.WithGrace(time.Hour))
	checks.Register("database", func(context.Context) error { return database })

	logs := &bytes.Buffer{}
	mux := admin.New(slog.New(slog.NewTextHandler(logs, nil)), admin.WithHealth(checks))
	get(t, mux, "/ready")

	database = errors.New("connection reset")
	for range 3 {
		got := get(t, mux, "/ready")
		if got.Code != http.StatusOK || got.Header().Get("Retry-After") != "" || !strings.Contains(got.Body.String(), `"status":"degraded"`) {
			t.Fatalf("GET /ready within the grace = %d %s, want 200 with the check degraded", got.Code, got.Body)
		}
	}
	if n := strings.Count(logs.String(), "health check failed"); n != 1 || !strings.Contains(logs.String(), "status=degraded") {
		t.Errorf("three probes of one failure logged %d lines, want one with status=degraded: %s", n, logs)
	}

	// A prober that hangs up fails the check with its own cancellation.
	// That is not a change of the dependency.
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	before := logs.Len()
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(gone, http.MethodGet, "/ready", nil))
	if logs.Len() != before {
		t.Errorf("a probe that was canceled logged: %s", logs.String()[before:])
	}

	database = nil
	get(t, mux, "/ready")
	get(t, mux, "/ready")
	if n := strings.Count(logs.String(), "health check recovered"); n != 1 {
		t.Errorf("the recovery was logged %d times, want once: %s", n, logs)
	}
}

func TestMetricsAndPprofAreServedWhenAskedFor(t *testing.T) {
	t.Parallel()
	metrics := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "requests_total 1\n") })
	mux := admin.New(slog.New(slog.DiscardHandler), admin.WithMetrics(metrics), admin.WithPprof())

	if got := get(t, mux, "/metrics"); got.Code != http.StatusOK || got.Body.String() != "requests_total 1\n" {
		t.Errorf("GET /metrics = %d %q, want the handler's answer", got.Code, got.Body)
	}
	if got := get(t, mux, "/debug/pprof/"); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "goroutine\t") || !strings.Contains(got.Body.String(), "heap\t") {
		t.Errorf("GET /debug/pprof/ = %d %q, want the list of profiles", got.Code, got.Body)
	}
	if got := get(t, mux, "/debug/pprof/goroutine?debug=1"); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "goroutine profile") {
		t.Errorf("GET /debug/pprof/goroutine?debug=1 = %d, want the profile as text", got.Code)
	}
	if got := get(t, mux, "/debug/pprof/heap"); got.Code != http.StatusOK || got.Body.Len() == 0 || got.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("GET /debug/pprof/heap = %d, %d bytes, want the profile go tool pprof reads", got.Code, got.Body.Len())
	}
	if got := get(t, mux, "/debug/pprof/nothing"); got.Code != http.StatusNotFound {
		t.Errorf("GET /debug/pprof/nothing = %d, want 404", got.Code)
	}
	for _, path := range []string{"/debug/pprof/profile?seconds=0", "/debug/pprof/profile?seconds=301", "/debug/pprof/trace?seconds=soon", "/debug/pprof/heap?seconds=30", "/debug/pprof/profile?seconds=9223372036854775807"} {
		if got := get(t, mux, path); got.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", path, got.Code)
		}
	}

	// The mux is the caller's to add to.
	mux.HandleFunc("GET /queue/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if got := get(t, mux, "/queue/"); got.Code != http.StatusNoContent {
		t.Errorf("GET /queue/ = %d, want the route added to the mux", got.Code)
	}
}

// A CPU profile and a trace run for the seconds asked for, and end early
// when the client goes away.
func TestACPUProfileAndATraceRunForTheTimeAskedFor(t *testing.T) {
	mux := admin.New(slog.New(slog.DiscardHandler), admin.WithPprof())

	for _, path := range []string{"/debug/pprof/profile?seconds=1", "/debug/pprof/trace?seconds=1"} {
		start := time.Now()
		got := get(t, mux, path)
		if got.Code != http.StatusOK || got.Body.Len() == 0 || time.Since(start) < time.Second {
			t.Errorf("GET %s = %d, %d bytes after %s, want a profile of one second", path, got.Code, got.Body.Len(), time.Since(start))
		}
	}

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequestWithContext(gone, http.MethodGet, "/debug/pprof/profile?seconds=300", nil))
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("a profile whose client went away ran for %s", took)
	}
}

// Linking this package must not put a profiler on the mux a program gets
// when it serves with a nil handler.
func TestTheDefaultMuxHasNoProfiler(t *testing.T) {
	admin.New(slog.New(slog.DiscardHandler), admin.WithPprof())
	if got := get(t, http.DefaultServeMux, "/debug/pprof/"); got.Code != http.StatusNotFound {
		t.Errorf("GET /debug/pprof/ on http.DefaultServeMux = %d, want 404", got.Code)
	}
}
