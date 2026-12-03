// Package queueadmin lets an operator look at the job queue and act on it
// over HTTP: the depth of each queue and kind, the jobs that failed with
// their errors, the jobs that wait or run, and two actions, retrying a
// failed job and canceling one that has not ended.
//
// It is an http.Handler to mount on the port the worker already serves its
// metrics on, never on the public API:
//
//	admin := queueadmin.New(jobs, logger, os.Getenv("QUEUE_ADMIN_TOKEN"))
//	mux.Handle("/queue/", http.StripPrefix("/queue", admin))
//
// Every route that reads or changes the queue needs the token, as
// "Authorization: Bearer <token>". The page at the root is static and holds
// no data: it asks for the token, keeps it for the tab, and calls the JSON
// routes with it.
//
//	GET  /queues                  the state of each queue, and of each kind in it
//	GET  /failed                  failed jobs, newest first
//	GET  /jobs                    jobs that wait or run, newest first
//	POST /jobs/{id}/retry         puts a failed job back in its queue
//	POST /jobs/{id}/cancel        cancels a job that has not ended
//
// The lists take queue, kind, limit (50, at most 500) and before (the id of
// the last job of the previous page, which the answer gives as next_before);
// /jobs also takes state, queued or running. A retry and a cancel answer 204.
// A retry keeps the steps the job finished, which both lists give as steps;
// with ?from=start it forgets them and the job does all its work again.
// An error is {"code": "...", "error": "..."}: the code is stable
// (unauthorized, invalid_request, not_found, internal), the text is for a
// person.
//
// Payloads are shown as they are stored, unless the handler is built with
// [WithoutPayloads]. Errors are always shown as the handlers returned them:
// an error must not quote personal data or a secret, here as in the log.
//
// The lists read the table newest first with no index of their own. That
// suits a person looking at a queue; dashboards read the worker's metrics.
package queueadmin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/imlargo/medusa/postgres/queue"
)

//go:embed page
var pageFiles embed.FS

// MinTokenLength is the shortest token New accepts, in bytes. The token is
// the only thing between the network and the queue.
const MinTokenLength = 32

// maxLimit is the most jobs one request lists.
const maxLimit = 500

// Option configures the handler.
type Option func(*handler)

// WithoutPayloads leaves the payload out of every job listed, for queues
// whose payloads hold personal data or secrets. It hides nothing else: the
// error of a job is listed as its handler returned it.
func WithoutPayloads() Option {
	return func(h *handler) { h.payloads = false }
}

type handler struct {
	jobs     *queue.Client
	logger   *slog.Logger
	token    [sha256.Size]byte
	payloads bool
}

// New returns the admin handler of the queue jobs reads. Requests are
// authorized with token, and each retry and cancel is logged. It panics on
// a token shorter than [MinTokenLength] or with a space around it (a secret
// read from a file with its line break), which is a wiring mistake: check
// the configuration before, and do not mount the handler without one.
func New(jobs *queue.Client, logger *slog.Logger, token string, opts ...Option) http.Handler {
	if len(token) < MinTokenLength {
		panic("queueadmin: the token must be at least " + strconv.Itoa(MinTokenLength) + " bytes")
	}
	if token != strings.TrimSpace(token) {
		panic("queueadmin: the token starts or ends with a space or a line break")
	}

	h := &handler{jobs: jobs, logger: logger, token: sha256.Sum256([]byte(token)), payloads: true}
	for _, opt := range opts {
		opt(h)
	}

	// The embedded directory is there: the build fails without it.
	page, _ := fs.Sub(pageFiles, "page")

	mux := http.NewServeMux()
	mux.Handle("GET /{$}", static(page, "index.html", "text/html; charset=utf-8"))
	mux.Handle("GET /page.js", static(page, "page.js", "text/javascript; charset=utf-8"))
	mux.Handle("GET /page.css", static(page, "page.css", "text/css; charset=utf-8"))
	mux.Handle("GET /queues", h.authorized(h.queues))
	mux.Handle("GET /failed", h.authorized(h.failed))
	mux.Handle("GET /jobs", h.authorized(h.active))
	mux.Handle("POST /jobs/{id}/retry", h.authorized(h.retry))
	mux.Handle("POST /jobs/{id}/cancel", h.authorized(h.cancel))
	return mux
}

// static serves one embedded file. The page loads nothing from anywhere
// else and cannot be framed.
func static(files fs.FS, name, contentType string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body, err := fs.ReadFile(files, name)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		header := w.Header()
		header.Set("Content-Type", contentType)
		header.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	})
}

// authorized runs next only for a request that carries the token.
func (h *handler) authorized(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
		// Hashed first: the comparison then takes the same time whatever
		// the length of what was sent.
		sent := sha256.Sum256([]byte(strings.TrimSpace(token)))
		if !found || !strings.EqualFold(scheme, "bearer") || subtle.ConstantTimeCompare(sent[:], h.token[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			h.logger.WarnContext(r.Context(), "queue admin: a request without the token", slog.String("remote", r.RemoteAddr))
			problem(w, http.StatusUnauthorized, "the queue admin token is missing or wrong")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	})
}

type kindView struct {
	Kind      string `json:"kind"`
	Ready     int64  `json:"ready"`
	Scheduled int64  `json:"scheduled"`
	Running   int64  `json:"running"`
	Failed    int64  `json:"failed"`
}

type queueView struct {
	Queue     string `json:"queue"`
	Ready     int64  `json:"ready"`
	Scheduled int64  `json:"scheduled"`
	Running   int64  `json:"running"`
	Failed    int64  `json:"failed"`
	// OldestReadySeconds is how long the oldest ready job has waited.
	OldestReadySeconds float64    `json:"oldest_ready_seconds"`
	Kinds              []kindView `json:"kinds"`
}

func (h *handler) queues(w http.ResponseWriter, r *http.Request) {
	stats, err := h.jobs.Stats(r.Context())
	if err != nil {
		h.failedTo(w, r, "read the queues", err)
		return
	}
	kinds, err := h.jobs.KindStats(r.Context())
	if err != nil {
		h.failedTo(w, r, "read the queues", err)
		return
	}

	views := make([]queueView, 0, len(stats))
	at := make(map[string]int, len(stats))
	for _, s := range stats {
		at[s.Queue] = len(views)
		views = append(views, queueView{
			Queue: s.Queue, Ready: s.Ready, Scheduled: s.Scheduled, Running: s.Running, Failed: s.Failed,
			OldestReadySeconds: s.OldestReady.Seconds(),
			Kinds:              []kindView{},
		})
	}
	for _, k := range kinds {
		i, known := at[k.Queue]
		if !known {
			// A queue that got its first job between the two reads.
			at[k.Queue] = len(views)
			i = len(views)
			views = append(views, queueView{Queue: k.Queue, Kinds: []kindView{}})
		}
		views[i].Kinds = append(views[i].Kinds, kindView{Kind: k.Kind, Ready: k.Ready, Scheduled: k.Scheduled, Running: k.Running, Failed: k.Failed})
	}
	respond(w, http.StatusOK, map[string]any{"queues": views})
}

type failedView struct {
	ID        int64           `json:"id"`
	Queue     string          `json:"queue"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Attempts  int             `json:"attempts"`
	LastError string          `json:"last_error"`
	FailedAt  time.Time       `json:"failed_at"`
	Steps     []string        `json:"steps"`
}

func (h *handler) failed(w http.ResponseWriter, r *http.Request) {
	page, ok := readPage(w, r)
	if !ok {
		return
	}

	jobs, err := h.jobs.Failed(r.Context(), queue.FailedFilter{Queue: page.queue, Kind: page.kind, Limit: page.limit, BeforeID: page.before})
	if err != nil {
		h.failedTo(w, r, "list the failed jobs", err)
		return
	}

	views := make([]failedView, len(jobs))
	for i, job := range jobs {
		views[i] = failedView{ID: job.ID, Queue: job.Queue, Kind: job.Kind, Attempts: job.Attempts, LastError: job.LastError, FailedAt: job.FailedAt, Steps: named(job.Steps)}
		if h.payloads {
			views[i].Payload = job.Payload
		}
	}
	respond(w, http.StatusOK, map[string]any{"jobs": views, "next_before": nextBefore(len(jobs), page.limit, func(i int) int64 { return jobs[i].ID })})
}

type activeView struct {
	ID              int64           `json:"id"`
	Queue           string          `json:"queue"`
	Kind            string          `json:"kind"`
	Payload         json.RawMessage `json:"payload,omitempty"`
	State           string          `json:"state"`
	Attempts        int             `json:"attempts"`
	MaxAttempts     int             `json:"max_attempts"`
	LastError       string          `json:"last_error"`
	EnqueuedAt      time.Time       `json:"enqueued_at"`
	ScheduledFor    time.Time       `json:"scheduled_for"`
	StartedAt       *time.Time      `json:"started_at"`
	CancelRequested bool            `json:"cancel_requested"`
	Steps           []string        `json:"steps"`
}

func (h *handler) active(w http.ResponseWriter, r *http.Request) {
	page, ok := readPage(w, r)
	if !ok {
		return
	}
	state := queue.State(r.URL.Query().Get("state"))
	switch state {
	case "", queue.StateQueued, queue.StateRunning:
	default:
		problem(w, http.StatusBadRequest, "state is queued or running")
		return
	}

	jobs, err := h.jobs.Active(r.Context(), queue.ActiveFilter{Queue: page.queue, Kind: page.kind, State: state, Limit: page.limit, BeforeID: page.before})
	if err != nil {
		h.failedTo(w, r, "list the jobs", err)
		return
	}

	views := make([]activeView, len(jobs))
	for i, job := range jobs {
		views[i] = activeView{
			ID: job.ID, Queue: job.Queue, Kind: job.Kind, State: string(job.State),
			Attempts: job.Attempts, MaxAttempts: job.MaxAttempts, LastError: job.LastError,
			EnqueuedAt: job.EnqueuedAt, ScheduledFor: job.ScheduledFor, CancelRequested: job.CancelRequested,
			Steps: named(job.Steps),
		}
		if !job.StartedAt.IsZero() {
			views[i].StartedAt = &job.StartedAt
		}
		if h.payloads {
			views[i].Payload = job.Payload
		}
	}
	respond(w, http.StatusOK, map[string]any{"jobs": views, "next_before": nextBefore(len(jobs), page.limit, func(i int) int64 { return jobs[i].ID })})
}

// named is steps as JSON shows them: a job without steps has an empty list,
// never null.
func named(steps []string) []string {
	if steps == nil {
		return []string{}
	}
	return steps
}

// retryFromStart is the value of from that makes a retry forget the steps
// the job finished.
const retryFromStart = "start"

func (h *handler) retry(w http.ResponseWriter, r *http.Request) {
	const refused = "it is not a failed job: it does not exist, or was already retried"
	switch from := r.URL.Query().Get("from"); from {
	case "":
		h.act(w, r, "retried", refused, h.jobs.Retry)
	case retryFromStart:
		h.act(w, r, "retried from the start", refused, h.jobs.RetryFromStart)
	default:
		problem(w, http.StatusBadRequest, "from is start, or left out")
	}
}

func (h *handler) cancel(w http.ResponseWriter, r *http.Request) {
	h.act(w, r, "canceled", "it is not a job that can be canceled: it does not exist, or already ended", h.jobs.CancelJob)
}

// act runs one action on the job in the path, and logs it: an operator's
// change to the queue leaves a line.
func (h *handler) act(w http.ResponseWriter, r *http.Request, done, refused string, do func(ctx context.Context, id int64) (bool, error)) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		problem(w, http.StatusBadRequest, "the id of a job is a positive number")
		return
	}

	changed, err := do(r.Context(), id)
	if err != nil {
		h.failedTo(w, r, "change the job", err)
		return
	}
	if !changed {
		problem(w, http.StatusNotFound, refused)
		return
	}

	h.logger.InfoContext(r.Context(), "queue admin: a job was changed", slog.String("change", done), slog.Int64("job", id), slog.String("remote", r.RemoteAddr))
	w.WriteHeader(http.StatusNoContent)
}

// page is what every list reads from its query.
type page struct {
	queue, kind string
	limit       int
	before      int64
}

const defaultLimit = 50

func readPage(w http.ResponseWriter, r *http.Request) (page, bool) {
	query := r.URL.Query()
	p := page{queue: query.Get("queue"), kind: query.Get("kind"), limit: defaultLimit}

	if raw := query.Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > maxLimit {
			problem(w, http.StatusBadRequest, "limit is a number from 1 to "+strconv.Itoa(maxLimit))
			return page{}, false
		}
		p.limit = limit
	}
	if raw := query.Get("before"); raw != "" {
		before, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || before < 1 {
			problem(w, http.StatusBadRequest, "before is the id of a job")
			return page{}, false
		}
		p.before = before
	}
	return p, true
}

// nextBefore is the before of the next page: the id of the last job of a
// full page, and nil when this page was the last.
func nextBefore(count, limit int, id func(i int) int64) *int64 {
	if count < limit || count == 0 {
		return nil
	}
	last := id(count - 1)
	return &last
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	// The client went away: nothing to do about it.
	_ = json.NewEncoder(w).Encode(body)
}

// codes are what a script matches an error on.
var codes = map[int]string{
	http.StatusBadRequest:          "invalid_request",
	http.StatusUnauthorized:        "unauthorized",
	http.StatusNotFound:            "not_found",
	http.StatusInternalServerError: "internal",
}

func problem(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]string{"code": codes[status], "error": message})
}

// failedTo answers 500 with what was being done, and logs why: the cause
// may quote a statement or an address.
func (h *handler) failedTo(w http.ResponseWriter, r *http.Request, what string, err error) {
	// A client that went away is not a failure of the queue.
	if r.Context().Err() == nil {
		h.logger.ErrorContext(r.Context(), "queue admin: a request failed", slog.String("doing", what), slog.Any("error", err))
	}
	problem(w, http.StatusInternalServerError, "could not "+what)
}
