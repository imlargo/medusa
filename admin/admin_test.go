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

func TestMetricsAndPprofAreServedWhenAskedFor(t *testing.T) {
	t.Parallel()
	metrics := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "requests_total 1\n") })
	mux := admin.New(slog.New(slog.DiscardHandler), admin.WithMetrics(metrics), admin.WithPprof())

	if got := get(t, mux, "/metrics"); got.Code != http.StatusOK || got.Body.String() != "requests_total 1\n" {
		t.Errorf("GET /metrics = %d %q, want the handler's answer", got.Code, got.Body)
	}
	if got := get(t, mux, "/debug/pprof/"); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "goroutine") {
		t.Errorf("GET /debug/pprof/ = %d, want the index of profiles", got.Code)
	}
	if got := get(t, mux, "/debug/pprof/goroutine?debug=1"); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "goroutine profile") {
		t.Errorf("GET /debug/pprof/goroutine = %d, want the profile", got.Code)
	}
	if got := get(t, mux, "/debug/pprof/cmdline"); got.Code != http.StatusOK {
		t.Errorf("GET /debug/pprof/cmdline = %d, want 200", got.Code)
	}

	// The mux is the caller's to add to.
	mux.HandleFunc("GET /queue/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if got := get(t, mux, "/queue/"); got.Code != http.StatusNoContent {
		t.Errorf("GET /queue/ = %d, want the route added to the mux", got.Code)
	}
}
