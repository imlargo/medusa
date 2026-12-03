package bootstrap

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/imlargo/medusa/metrics"
)

// With ADMIN_PORT the metrics leave the port the API's clients reach, and
// the admin listener serves them with the probes and the profiler. The
// probes stay on both: a load balancer looks for them on the port it sends
// requests to.
func TestTheAdminListenerTakesTheMetricsOffThePublicPort(t *testing.T) {
	t.Parallel()

	c := newTestContainer(t, func(c *Container) {
		registry := prometheus.NewRegistry()
		httpMetrics, err := metrics.NewHTTP(registry)
		if err != nil {
			t.Fatalf("NewHTTP() = %v", err)
		}
		c.Metrics = httpMetrics
		c.MetricsRegistry = registry
		c.Config.Server.AdminPort = 9090
	})

	public := newRouter(c)
	if got := get(t, public, "/metrics").Code; got != http.StatusNotFound {
		t.Errorf("GET /metrics on the public port = %d, want 404 with an admin port set", got)
	}
	if got := get(t, public, "/debug/pprof/").Code; got != http.StatusNotFound {
		t.Errorf("GET /debug/pprof/ on the public port = %d, want 404", got)
	}
	for _, path := range []string{"/health", "/ready"} {
		if got := get(t, public, path).Code; got != http.StatusOK {
			t.Errorf("GET %s on the public port = %d, want 200", path, got)
		}
	}

	private := newAdmin(c)
	for _, path := range []string{"/health", "/ready", "/metrics", "/debug/pprof/"} {
		recorder := httptest.NewRecorder()
		private.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK {
			t.Errorf("GET %s on the admin port = %d, want 200", path, recorder.Code)
		}
	}

	// The requests above were counted, and the admin listener reports them.
	recorder := httptest.NewRecorder()
	private.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if !strings.Contains(recorder.Body.String(), `http_requests_total{method="GET",path="/health",status="200"}`) {
		t.Errorf("GET /metrics on the admin port does not report the API's requests: %s", recorder.Body)
	}
	// No route of the API is on it.
	recorder = httptest.NewRecorder()
	private.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/auth/me", nil))
	if recorder.Code != http.StatusNotFound {
		t.Errorf("GET /v1/auth/me on the admin port = %d, want 404", recorder.Code)
	}
}

// Without metrics the admin listener still has the probes and the profiler.
func TestTheAdminListenerWithoutMetrics(t *testing.T) {
	t.Parallel()
	private := newAdmin(newTestContainer(t, nil))

	for path, want := range map[string]int{"/health": http.StatusOK, "/ready": http.StatusOK, "/debug/pprof/": http.StatusOK, "/metrics": http.StatusNotFound} {
		recorder := httptest.NewRecorder()
		private.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if recorder.Code != want {
			t.Errorf("GET %s = %d, want %d", path, recorder.Code, want)
		}
	}
}
