package bootstrap

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/store"
)

func TestTheWorkerServesTheQueueAdminOnlyWithAToken(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	jobs := store.NewJobs(pool)
	if _, _, err := account.KindPasswordReset.Enqueue(t.Context(), jobs, account.PasswordResetJob{Email: "someone@example.com"}); err != nil {
		t.Fatal(err)
	}

	const token = "a-token-of-at-least-thirty-two-bytes"
	logger := slog.New(slog.DiscardHandler)
	get := func(handler http.Handler, path, authorization string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		if authorization != "" {
			request.Header.Set("Authorization", authorization)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}

	off := workerAdmin(prometheus.NewRegistry(), jobs, logger, "")
	for _, path := range []string{"/queue/", "/queue/jobs", "/queue/queues"} {
		if got := get(off, path, "Bearer "+token); got.Code != http.StatusNotFound {
			t.Errorf("GET %s without a configured token = %d, want 404", path, got.Code)
		}
	}
	if got := get(off, "/health", ""); got.Code != http.StatusOK {
		t.Errorf("GET /health = %d, want 200", got.Code)
	}

	on := workerAdmin(prometheus.NewRegistry(), jobs, logger, token)
	if got := get(on, "/queue/", ""); got.Code != http.StatusOK || !strings.Contains(got.Header().Get("Content-Type"), "text/html") {
		t.Errorf("GET /queue/ = %d %q, want the page", got.Code, got.Header().Get("Content-Type"))
	}
	if got := get(on, "/queue/jobs", ""); got.Code != http.StatusUnauthorized {
		t.Errorf("GET /queue/jobs without the token = %d, want 401", got.Code)
	}
	got := get(on, "/queue/jobs", "Bearer "+token)
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), account.KindPasswordReset.Name) {
		t.Fatalf("GET /queue/jobs = %d %s, want the waiting job", got.Code, got.Body)
	}
	// The job carries an address: the app lists it without its payload.
	if strings.Contains(got.Body.String(), "someone@example.com") {
		t.Errorf("GET /queue/jobs shows the address in a payload: %s", got.Body)
	}
	if got := get(on, "/metrics", ""); got.Code != http.StatusOK {
		t.Errorf("GET /metrics = %d, want 200", got.Code)
	}
}
