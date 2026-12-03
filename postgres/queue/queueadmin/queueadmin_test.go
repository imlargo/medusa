package queueadmin_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/postgres/queue/queueadmin"
)

var noMigrations = fstest.MapFS{"00001_init.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}

const token = "a-token-of-at-least-thirty-two-bytes"

type fixture struct {
	jobs    *queue.Client
	pool    *pgxpool.Pool
	handler http.Handler
	logs    *bytes.Buffer
}

func setup(t *testing.T, opts ...queueadmin.Option) fixture {
	t.Helper()
	pool := pgtest.New(t, noMigrations)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the queue: %v", err)
	}
	jobs := queue.New(pool)
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	return fixture{jobs: jobs, pool: pool, logs: logs, handler: queueadmin.New(jobs, logger, token, opts...)}
}

// do sends a request with the token and decodes a JSON answer into out.
func (f fixture) do(t *testing.T, method, path string, out any) int {
	t.Helper()
	return f.send(t, method, path, "Bearer "+token, out)
}

func (f fixture) send(t *testing.T, method, path, authorization string, out any) int {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, request)
	if out != nil {
		if err := json.Unmarshal(recorder.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s answered %d %q, not JSON: %v", method, path, recorder.Code, recorder.Body.String(), err)
		}
	}
	return recorder.Code
}

func (f fixture) enqueue(t *testing.T, kind string, payload any, opts ...queue.EnqueueOption) int64 {
	t.Helper()
	id, _, err := f.jobs.Enqueue(t.Context(), kind, payload, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f fixture) fail(t *testing.T, id int64, message string) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(),
		"UPDATE medusa_jobs SET status = 'failed', attempts = max_attempts, last_error = $2, finished_at = now() WHERE id = $1", id, message); err != nil {
		t.Fatal(err)
	}
}

type jobView struct {
	ID              int64           `json:"id"`
	Queue           string          `json:"queue"`
	Kind            string          `json:"kind"`
	Payload         json.RawMessage `json:"payload"`
	State           string          `json:"state"`
	Attempts        int             `json:"attempts"`
	LastError       string          `json:"last_error"`
	FailedAt        time.Time       `json:"failed_at"`
	StartedAt       *time.Time      `json:"started_at"`
	CancelRequested bool            `json:"cancel_requested"`
	Steps           []string        `json:"steps"`
}

type listView struct {
	Jobs       []jobView `json:"jobs"`
	NextBefore *int64    `json:"next_before"`
}

func TestNewRefusesAShortToken(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Error("New() took a token of five bytes")
		}
	}()
	queueadmin.New(nil, slog.New(slog.DiscardHandler), "short")
}

func TestNewRefusesATokenWithALineBreak(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Error("New() took a token that ends with a line break, which no request could send")
		}
	}()
	queueadmin.New(nil, slog.New(slog.DiscardHandler), token+"\n")
}

func TestEveryRouteOfTheQueueNeedsTheToken(t *testing.T) {
	t.Parallel()
	f := setup(t)
	id := f.enqueue(t, "mail.send", nil, queue.After(time.Hour))

	routes := []struct{ method, path string }{
		{http.MethodGet, "/queues"},
		{http.MethodGet, "/failed"},
		{http.MethodGet, "/jobs"},
		{http.MethodPost, "/jobs/" + strconv.FormatInt(id, 10) + "/retry"},
		{http.MethodPost, "/jobs/" + strconv.FormatInt(id, 10) + "/cancel"},
	}
	credentials := map[string]string{
		"no header":        "",
		"another token":    "Bearer " + strings.Repeat("x", len(token)),
		"a prefix of it":   "Bearer " + token[:len(token)-1],
		"another scheme":   "Basic " + token,
		"the token alone":  token,
		"an empty bearer":  "Bearer ",
		"it and something": "Bearer " + token + "x",
	}
	for _, route := range routes {
		for name, authorization := range credentials {
			var body map[string]string
			if status := f.send(t, route.method, route.path, authorization, &body); status != http.StatusUnauthorized || body["error"] == "" || body["code"] != "unauthorized" {
				t.Errorf("%s %s with %s = %d %v, want 401 with the code unauthorized", route.method, route.path, name, status, body)
			}
		}
	}

	// Nothing was canceled by the requests that were refused.
	var list listView
	if status := f.do(t, http.MethodGet, "/jobs", &list); status != http.StatusOK || len(list.Jobs) != 1 {
		t.Errorf("GET /jobs = %d %+v, want the job still waiting", status, list)
	}
	// The scheme is not case sensitive.
	if status := f.send(t, http.MethodGet, "/queues", "bearer "+token, nil); status != http.StatusOK {
		t.Errorf("GET /queues with a lowercase scheme = %d, want 200", status)
	}
}

func TestThePageIsServedWithoutTheTokenAndHoldsNoData(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.enqueue(t, "mail.send", map[string]string{"to": "someone@example.com"})

	for path, contentType := range map[string]string{
		"/":         "text/html; charset=utf-8",
		"/page.js":  "text/javascript; charset=utf-8",
		"/page.css": "text/css; charset=utf-8",
	} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		recorder := httptest.NewRecorder()
		f.handler.ServeHTTP(recorder, request)

		if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != contentType || recorder.Body.Len() == 0 {
			t.Errorf("GET %s = %d %q, %d bytes, want 200 %q with a body", path, recorder.Code, recorder.Header().Get("Content-Type"), recorder.Body.Len(), contentType)
		}
		if strings.Contains(recorder.Body.String(), "someone@example.com") {
			t.Errorf("GET %s holds a payload of the queue", path)
		}
		policy := recorder.Header().Get("Content-Security-Policy")
		if !strings.Contains(policy, "default-src 'none'") || !strings.Contains(policy, "frame-ancestors 'none'") || strings.Contains(policy, "unsafe-inline") {
			t.Errorf("GET %s has the policy %q, want one that loads nothing from elsewhere and cannot be framed", path, policy)
		}
	}

	if status := f.send(t, http.MethodGet, "/nothing", "Bearer "+token, nil); status != http.StatusNotFound {
		t.Errorf("GET /nothing = %d, want 404", status)
	}
	if status := f.send(t, http.MethodPost, "/queues", "Bearer "+token, nil); status != http.StatusMethodNotAllowed {
		t.Errorf("POST /queues = %d, want 405", status)
	}
}

func TestQueuesShowsTheDepthOfEachQueueAndKind(t *testing.T) {
	t.Parallel()
	f := setup(t)

	f.enqueue(t, "mail.send", nil, queue.In("mail"))
	f.enqueue(t, "mail.send", nil, queue.In("mail"), queue.After(time.Hour))
	f.enqueue(t, "mail.digest", nil, queue.In("mail"))
	f.fail(t, f.enqueue(t, "report.export", nil), "the bucket is gone")

	var body struct {
		Queues []struct {
			Queue              string  `json:"queue"`
			Ready              int64   `json:"ready"`
			Scheduled          int64   `json:"scheduled"`
			Running            int64   `json:"running"`
			Failed             int64   `json:"failed"`
			OldestReadySeconds float64 `json:"oldest_ready_seconds"`
			Kinds              []struct {
				Kind      string `json:"kind"`
				Ready     int64  `json:"ready"`
				Scheduled int64  `json:"scheduled"`
				Failed    int64  `json:"failed"`
			} `json:"kinds"`
		} `json:"queues"`
	}
	if status := f.do(t, http.MethodGet, "/queues", &body); status != http.StatusOK {
		t.Fatalf("GET /queues = %d, want 200", status)
	}
	if len(body.Queues) != 2 {
		t.Fatalf("GET /queues = %+v, want two queues", body.Queues)
	}

	byName := map[string]int{}
	for i, q := range body.Queues {
		byName[q.Queue] = i
	}
	mail := body.Queues[byName["mail"]]
	if mail.Ready != 2 || mail.Scheduled != 1 || mail.Failed != 0 || len(mail.Kinds) != 2 {
		t.Fatalf("the mail queue = %+v, want 2 ready, 1 scheduled and two kinds", mail)
	}
	if digest, send := mail.Kinds[0], mail.Kinds[1]; digest.Kind != "mail.digest" || digest.Ready != 1 ||
		send.Kind != "mail.send" || send.Ready != 1 || send.Scheduled != 1 {
		t.Errorf("the kinds of the mail queue = %+v", mail.Kinds)
	}
	other := body.Queues[byName[queue.DefaultQueue]]
	if other.Failed != 1 || len(other.Kinds) != 1 || other.Kinds[0].Kind != "report.export" || other.Kinds[0].Failed != 1 {
		t.Errorf("the default queue = %+v, want one failed export", other)
	}
}

func TestQueuesOfAnEmptyQueueIsAnEmptyList(t *testing.T) {
	t.Parallel()
	f := setup(t)

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/queues", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, request)

	if got := strings.TrimSpace(recorder.Body.String()); recorder.Code != http.StatusOK || got != `{"queues":[]}` {
		t.Errorf("GET /queues = %d %s, want an empty list and not null", recorder.Code, got)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func TestFailedListsTheFailedJobsAndRetryPutsOneBack(t *testing.T) {
	t.Parallel()
	f := setup(t)

	first := f.enqueue(t, "report.export", map[string]int{"report": 1})
	second := f.enqueue(t, "mail.send", map[string]int{"user": 2}, queue.In("mail"))
	third := f.enqueue(t, "report.export", map[string]int{"report": 3})
	for _, id := range []int64{first, second, third} {
		f.fail(t, id, "the bucket is gone")
	}
	waiting := f.enqueue(t, "report.export", nil, queue.After(time.Hour))

	var all listView
	if status := f.do(t, http.MethodGet, "/failed", &all); status != http.StatusOK {
		t.Fatalf("GET /failed = %d, want 200", status)
	}
	if len(all.Jobs) != 3 || all.Jobs[0].ID != third || all.Jobs[2].ID != first || all.NextBefore != nil {
		t.Fatalf("GET /failed = %+v, want the three failed jobs, newest first, and no next page", all)
	}
	if job := all.Jobs[0]; job.Kind != "report.export" || job.Queue != queue.DefaultQueue || job.LastError != "the bucket is gone" ||
		string(job.Payload) != `{"report":3}` || job.FailedAt.IsZero() || job.Attempts == 0 {
		t.Errorf("the failed job = %+v, payload %s", job, job.Payload)
	}

	var page listView
	f.do(t, http.MethodGet, "/failed?limit=2", &page)
	if len(page.Jobs) != 2 || page.NextBefore == nil || *page.NextBefore != second {
		t.Fatalf("GET /failed?limit=2 = %+v, want two jobs and the second as the next page", page)
	}
	var rest listView
	f.do(t, http.MethodGet, "/failed?limit=2&before="+strconv.FormatInt(*page.NextBefore, 10), &rest)
	if len(rest.Jobs) != 1 || rest.Jobs[0].ID != first || rest.NextBefore != nil {
		t.Errorf("the page after = %+v, want the first job and no next page", rest)
	}

	var filtered listView
	f.do(t, http.MethodGet, "/failed?queue=mail&kind=mail.send", &filtered)
	if len(filtered.Jobs) != 1 || filtered.Jobs[0].ID != second {
		t.Errorf("GET /failed for one queue and kind = %+v, want the mail job", filtered)
	}

	if status := f.do(t, http.MethodPost, "/jobs/"+strconv.FormatInt(third, 10)+"/retry", nil); status != http.StatusNoContent {
		t.Fatalf("retry of a failed job = %d, want 204", status)
	}
	if !strings.Contains(f.logs.String(), "change=retried") || !strings.Contains(f.logs.String(), "job="+strconv.FormatInt(third, 10)) {
		t.Errorf("the retry left no line in the log: %s", f.logs)
	}
	var after listView
	f.do(t, http.MethodGet, "/failed", &after)
	if len(after.Jobs) != 2 {
		t.Errorf("GET /failed after a retry = %+v, want two jobs", after)
	}
	var active listView
	f.do(t, http.MethodGet, "/jobs?state=queued", &active)
	if len(active.Jobs) != 2 || active.Jobs[0].ID != waiting || active.Jobs[1].ID != third {
		t.Errorf("GET /jobs after a retry = %+v, want the waiting job and the retried one", active)
	}

	var refused map[string]string
	for name, path := range map[string]string{
		"a job retried twice":  "/jobs/" + strconv.FormatInt(third, 10) + "/retry",
		"a job that waits":     "/jobs/" + strconv.FormatInt(waiting, 10) + "/retry",
		"a job that never was": "/jobs/999999/retry",
	} {
		if status := f.do(t, http.MethodPost, path, &refused); status != http.StatusNotFound || refused["code"] != "not_found" {
			t.Errorf("retry of %s = %d %v, want 404 with an error", name, status, refused)
		}
	}
}

func TestJobsListsWhatWaitsAndCancelRemovesIt(t *testing.T) {
	t.Parallel()
	f := setup(t)

	soon := f.enqueue(t, "mail.send", map[string]int{"user": 1}, queue.In("mail"))
	later := f.enqueue(t, "report.export", map[string]int{"report": 2}, queue.After(time.Hour))
	f.fail(t, f.enqueue(t, "report.export", nil), "the bucket is gone")

	var list listView
	if status := f.do(t, http.MethodGet, "/jobs", &list); status != http.StatusOK {
		t.Fatalf("GET /jobs = %d, want 200", status)
	}
	if len(list.Jobs) != 2 || list.Jobs[0].ID != later || list.Jobs[1].ID != soon {
		t.Fatalf("GET /jobs = %+v, want the two jobs that wait, newest first", list)
	}
	if job := list.Jobs[1]; job.State != "queued" || job.Queue != "mail" || string(job.Payload) != `{"user":1}` || job.StartedAt != nil || job.CancelRequested {
		t.Errorf("the waiting job = %+v, payload %s", job, job.Payload)
	}

	var none listView
	f.do(t, http.MethodGet, "/jobs?state=running", &none)
	if none.Jobs == nil || len(none.Jobs) != 0 {
		t.Errorf("GET /jobs?state=running = %+v, want an empty list and not null", none)
	}

	if status := f.do(t, http.MethodPost, "/jobs/"+strconv.FormatInt(later, 10)+"/cancel", nil); status != http.StatusNoContent {
		t.Fatalf("cancel of a waiting job = %d, want 204", status)
	}
	if !strings.Contains(f.logs.String(), "change=canceled") {
		t.Errorf("the cancel left no line in the log: %s", f.logs)
	}
	var after listView
	f.do(t, http.MethodGet, "/jobs", &after)
	if len(after.Jobs) != 1 || after.Jobs[0].ID != soon {
		t.Errorf("GET /jobs after a cancel = %+v, want only the other job", after)
	}

	var refused map[string]string
	if status := f.do(t, http.MethodPost, "/jobs/"+strconv.FormatInt(later, 10)+"/cancel", &refused); status != http.StatusNotFound || refused["error"] == "" {
		t.Errorf("cancel of a job that is gone = %d %v, want 404 with an error", status, refused)
	}
}

func TestWhatARequestGetsWrongIsA400(t *testing.T) {
	t.Parallel()
	f := setup(t)

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/failed?limit=0"},
		{http.MethodGet, "/failed?limit=501"},
		{http.MethodGet, "/failed?limit=many"},
		{http.MethodGet, "/jobs?before=-1"},
		{http.MethodGet, "/jobs?before=x"},
		{http.MethodGet, "/jobs?state=failed"},
		{http.MethodPost, "/jobs/x/retry"},
		{http.MethodPost, "/jobs/0/retry"},
		{http.MethodPost, "/jobs/-4/cancel"},
	} {
		var body map[string]string
		if status := f.do(t, route.method, route.path, &body); status != http.StatusBadRequest || body["error"] == "" || body["code"] != "invalid_request" {
			t.Errorf("%s %s = %d %v, want 400 with an error", route.method, route.path, status, body)
		}
	}
}

func TestWithoutPayloadsLeavesThemOut(t *testing.T) {
	t.Parallel()
	f := setup(t, queueadmin.WithoutPayloads())

	f.enqueue(t, "mail.send", map[string]string{"to": "someone@example.com"})
	f.fail(t, f.enqueue(t, "mail.send", map[string]string{"to": "other@example.com"}), "refused")

	for _, path := range []string{"/jobs", "/failed"} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		f.handler.ServeHTTP(recorder, request)

		if body := recorder.Body.String(); recorder.Code != http.StatusOK || strings.Contains(body, "example.com") || strings.Contains(body, `"payload"`) || !strings.Contains(body, `"kind":"mail.send"`) {
			t.Errorf("GET %s = %d %s, want the job without its payload", path, recorder.Code, body)
		}
	}
}

func TestAnErrorOfTheDatabaseIsA500ThatSaysNothingOfIt(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.pool.Close()

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/queues"},
		{http.MethodGet, "/failed"},
		{http.MethodGet, "/jobs"},
		{http.MethodPost, "/jobs/1/retry"},
		{http.MethodPost, "/jobs/1/cancel"},
	} {
		var body map[string]string
		if status := f.do(t, route.method, route.path, &body); status != http.StatusInternalServerError || !strings.HasPrefix(body["error"], "could not ") || strings.Contains(body["error"], "pool") {
			t.Errorf("%s %s = %d %v, want 500 with what was being done and no cause", route.method, route.path, status, body)
		}
	}
	if !strings.Contains(f.logs.String(), "closed pool") {
		t.Errorf("the cause is not in the log: %s", f.logs)
	}
}

// A running job is not removed by a cancel: it is marked, and listed as
// such until its handler returns.
func TestCancelOfARunningJobMarksIt(t *testing.T) {
	t.Parallel()
	f := setup(t)

	id := f.enqueue(t, "render", nil)
	if _, err := f.pool.Exec(t.Context(), `
		UPDATE medusa_jobs
		SET status = 'running', attempts = 1, started_at = now(), lease_token = gen_random_uuid(),
		    lease_owner = 'a-worker', lease_expires = now() + interval '1 hour'
		WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}

	if status := f.do(t, http.MethodPost, "/jobs/"+strconv.FormatInt(id, 10)+"/cancel", nil); status != http.StatusNoContent {
		t.Fatalf("cancel of a running job = %d, want 204", status)
	}

	var list listView
	if status := f.do(t, http.MethodGet, "/jobs?state=running", &list); status != http.StatusOK || len(list.Jobs) != 1 {
		t.Fatalf("GET /jobs?state=running = %d %+v, want the running job", status, list)
	}
	if job := list.Jobs[0]; job.ID != id || job.State != "running" || !job.CancelRequested || job.StartedAt == nil || job.Attempts != 1 {
		t.Errorf("the running job after a cancel = %+v, want it marked, with when it started", job)
	}
}

// A job that runs in steps shows the ones it finished, where it failed and
// while it waits. A retry keeps them, and a retry from the start forgets
// them.
func TestTheStepsAJobFinishedAreShownAndARetryFromTheStartForgetsThem(t *testing.T) {
	t.Parallel()
	f := setup(t)

	finish := func(id int64, steps string) {
		t.Helper()
		if _, err := f.pool.Exec(t.Context(), "UPDATE medusa_jobs SET steps = $2::jsonb WHERE id = $1", id, steps); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(id int64) (steps string) {
		t.Helper()
		if err := f.pool.QueryRow(t.Context(), "SELECT steps::text FROM medusa_jobs WHERE id = $1", id).Scan(&steps); err != nil {
			t.Fatal(err)
		}
		return steps
	}

	kept := f.enqueue(t, "video.render", nil)
	forgotten := f.enqueue(t, "video.render", nil)
	plain := f.enqueue(t, "mail.send", nil)
	for _, id := range []int64{kept, forgotten} {
		finish(id, `{"upload": {"key": "a.mp4"}, "download": null}`)
	}
	for _, id := range []int64{kept, forgotten, plain} {
		f.fail(t, id, "the encoder crashed")
	}

	var failed listView
	if status := f.do(t, http.MethodGet, "/failed", &failed); status != http.StatusOK || len(failed.Jobs) != 3 {
		t.Fatalf("GET /failed = %d %+v, want the three jobs", status, failed)
	}
	if got := failed.Jobs[1].Steps; !slices.Equal(got, []string{"download", "upload"}) {
		t.Errorf("the steps of the failed job = %v, want download and upload, sorted", got)
	}
	if got := failed.Jobs[0].Steps; got == nil || len(got) != 0 {
		t.Errorf("the steps of a job without steps = %#v, want an empty list and not null", got)
	}

	path := func(id int64) string { return "/jobs/" + strconv.FormatInt(id, 10) + "/retry" }
	if status := f.do(t, http.MethodPost, path(kept), nil); status != http.StatusNoContent {
		t.Fatalf("retry = %d, want 204", status)
	}
	if got := stored(kept); !strings.Contains(got, "upload") {
		t.Errorf("the steps after a retry = %s, want them kept", got)
	}
	if status := f.do(t, http.MethodPost, path(forgotten)+"?from=start", nil); status != http.StatusNoContent {
		t.Fatalf("retry from the start = %d, want 204", status)
	}
	if got := stored(forgotten); got != "{}" {
		t.Errorf("the steps after a retry from the start = %s, want none", got)
	}
	if !strings.Contains(f.logs.String(), "retried from the start") {
		t.Errorf("the retry from the start left no line of its own in the log: %s", f.logs)
	}

	// The retried jobs wait again, one with its steps and one without.
	var active listView
	f.do(t, http.MethodGet, "/jobs", &active)
	if len(active.Jobs) != 2 || !slices.Equal(active.Jobs[1].Steps, []string{"download", "upload"}) || len(active.Jobs[0].Steps) != 0 {
		t.Errorf("GET /jobs after the retries = %+v, want the first job with its steps and the second without", active.Jobs)
	}

	var refused map[string]string
	if status := f.do(t, http.MethodPost, path(plain)+"?from=the-middle", &refused); status != http.StatusBadRequest || refused["code"] != "invalid_request" {
		t.Errorf("a retry from somewhere else = %d %v, want 400 invalid_request", status, refused)
	}
	if status := f.do(t, http.MethodPost, path(kept)+"?from=start", &refused); status != http.StatusNotFound {
		t.Errorf("a retry from the start of a job that waits = %d, want 404", status)
	}
}
