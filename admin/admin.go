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
// they also skip what the public one puts in front of a request: the rate
// limit, the timeout, the access log.
//
// New returns the mux, so a process adds what else belongs there: a worker
// mounts its queue admin on it. Registering one of the patterns below again
// panics, as any pattern registered twice on a mux does.
//
//	GET /health                 200 while the process runs
//	GET /ready                  200, or 503 when a check has failed or the process drains (WithHealth)
//	GET /metrics                (WithMetrics)
//	GET /debug/pprof/           the list of profiles (WithPprof)
//	GET /debug/pprof/{name}     heap, goroutine, allocs, block, mutex, threadcreate; ?debug=1 for text
//	GET /debug/pprof/profile    a CPU profile, for ?seconds=30
//	GET /debug/pprof/trace      an execution trace, for ?seconds=30
//
// The profiles are what "go tool pprof http://host:port/debug/pprof/heap"
// reads. Nothing here asks for a credential: the port is the boundary, so
// the listener binds an address the public network does not reach, and its
// port is not published.
package admin

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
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

// WithPprof serves the profiler under /debug/pprof/. A profile shows the
// functions of the program, their stacks and how much each allocates, and
// taking one costs CPU for as long as it runs: this is the reason the
// listener is private. A CPU profile or a trace runs for the seconds the
// request asks for, at most five minutes, whatever the write timeout of the
// server; one of each at a time. The other profiles are totals since the
// process started: ?seconds= on one of them, which go tool pprof -seconds
// sends to ask for the change over that time, is refused. Build the listener with a short shutdown
// timeout (httpserver.WithShutdownTimeout): nothing it serves is worth
// holding a shutdown for.
//
// It does not import net/http/pprof, which would put the profiler on
// http.DefaultServeMux for the whole program.
func WithPprof() Option {
	return func(c *config) { c.pprof = true }
}

// New returns a mux with GET /health and whatever opts add. A check that
// starts failing, gets worse or recovers is logged through logger, once per
// change and not at every probe.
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
		registerPprof(mux)
	}
	return mux
}

func ready(service *health.Service, logger *slog.Logger) http.Handler {
	// The status each check had at the probe before. An outage is probed
	// every few seconds by every prober: it is logged when it starts, when
	// it outlasts the grace and when it ends.
	var (
		mu   sync.Mutex
		last = make(map[string]string)
	)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		report := service.Check(r.Context())
		if r.Context().Err() != nil {
			// The prober hung up, which fails every check with its
			// cancellation: nothing was learned, and nobody reads the answer.
			return
		}

		mu.Lock()
		for _, result := range report.Checks {
			before, seen := last[result.Name]
			if !seen {
				before = health.StatusHealthy
			}
			last[result.Name] = result.Status
			if result.Status == before {
				continue
			}
			if result.Status == health.StatusHealthy {
				logger.InfoContext(r.Context(), "health check recovered", slog.String("check", result.Name))
				continue
			}
			logger.WarnContext(r.Context(), "health check failed",
				slog.String("check", result.Name), slog.String("status", result.Status), slog.Any("error", result.Err))
		}
		mu.Unlock()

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
