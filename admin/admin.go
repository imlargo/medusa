// Package admin serves what operators and machines ask a process, apart
// from what its clients ask: the probes, the metrics and the profiler.
//
// It is a handler for a listener of its own, on a port the public network
// does not reach:
//
//	mux := admin.New(logger,
//	    admin.WithHealth(checks),
//	    admin.WithMetrics(promhttp.HandlerFor(registry, promhttp.HandlerOpts{})),
//	    admin.WithPprof(),
//	)
//	server := httpserver.New(mux, logger, httpserver.WithPort(9090))
//
// On the public listener these routes tell anyone the routes of the API and
// their latencies, and let anyone start a CPU profile. On their own port
// they are also still served when the public listener is saturated, which
// is when they are needed.
//
// New returns the mux, so a process adds what else belongs there: a worker
// mounts its queue admin on it.
//
//	GET /health          200 while the process runs
//	GET /ready           200, or 503 when a check has failed or the process drains (WithHealth)
//	GET /metrics         (WithMetrics)
//	GET /debug/pprof/    the profiler of net/http/pprof (WithPprof)
//
// Nothing here asks for a credential: the port is the boundary.
package admin

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/pprof" //nolint:gosec // G108: served on the mux of a private listener, only with WithPprof
	"strconv"
	"time"

	"github.com/imlargo/medusa/health"
)

// retryAfter is what an unready instance tells the prober to wait.
const retryAfter = 10 * time.Second

type config struct {
	health  *health.Service
	metrics http.Handler
	pprof   bool
}

// Option configures what the mux serves.
type Option func(*config)

// WithHealth serves GET /ready from the checks of service: the report as
// JSON, with 503 and Retry-After when a check has failed or the process is
// draining. Why a check failed goes to the log and never to the response.
func WithHealth(service *health.Service) Option {
	return func(c *config) { c.health = service }
}

// WithMetrics serves GET /metrics with handler, usually promhttp's.
func WithMetrics(handler http.Handler) Option {
	return func(c *config) { c.metrics = handler }
}

// WithPprof serves the profiler under /debug/pprof/. A profile holds the
// process's memory and costs CPU while it is taken: this is the reason the
// listener is private.
func WithPprof() Option {
	return func(c *config) { c.pprof = true }
}

// New returns a mux with GET /health and whatever opts add. Failed checks
// are logged through logger.
func New(logger *slog.Logger, opts ...Option) *http.ServeMux {
	var cfg config
	for _, opt := range opts {
		opt(&cfg)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, health.Report{Status: health.StatusHealthy})
	})
	if cfg.health != nil {
		mux.Handle("GET /ready", ready(cfg.health, logger))
	}
	if cfg.metrics != nil {
		mux.Handle("GET /metrics", cfg.metrics)
	}
	if cfg.pprof {
		// Index serves the named profiles (heap, goroutine, ...) too.
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	return mux
}

func ready(service *health.Service, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		report := service.Check(r.Context())
		for _, result := range report.Checks {
			if result.Err != nil {
				logger.WarnContext(r.Context(), "health check failed",
					slog.String("check", result.Name), slog.String("status", result.Status), slog.Any("error", result.Err))
			}
		}

		if report.Status == health.StatusUnhealthy {
			w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())))
			respond(w, http.StatusServiceUnavailable, report)
			return
		}
		respond(w, http.StatusOK, report)
	})
}

func respond(w http.ResponseWriter, status int, report health.Report) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	// The prober went away: nothing to do about it.
	_ = json.NewEncoder(w).Encode(report)
}
