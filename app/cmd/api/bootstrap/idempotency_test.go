package bootstrap

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/middleware"
	"github.com/imlargo/medusa/postgres/idempotency"
	"github.com/imlargo/medusa/postgres/pgtest"

	"github.com/imlargo/medusa/app/internal/database/migrations"
)

// A publish sent twice with one Idempotency-Key lands once, through the real
// router, the authentication and the store in Postgres.
func TestPublishWithAnIdempotencyKeyLandsOnce(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	if err := idempotency.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the idempotency store: %v", err)
	}

	container := newTestContainer(t, func(c *Container) { c.Idempotency = idempotency.New(pool) })
	router := newRouter(container)

	publish := func(userID int64, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		token, err := container.JWT.Sign(userID, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatalf("sign a token: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "/v1/events/publish", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			req.Header.Set(middleware.IdempotencyKeyHeader, key)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	const body = `{"event":"ping","data":{"n":1}}`

	first := publish(1, "key-1", body)
	if first.Code != http.StatusCreated {
		t.Fatalf("first publish = %d %s, want 201", first.Code, first.Body)
	}

	again := publish(1, "key-1", body)
	if again.Code != http.StatusCreated || again.Body.String() != first.Body.String() {
		t.Errorf("the same key again = %d %s, want the first answer: %s", again.Code, again.Body, first.Body)
	}
	if again.Header().Get(middleware.IdempotencyReplayedHeader) != "true" {
		t.Error("the second answer is not marked as replayed")
	}

	// The offset moves only when an event is appended.
	if next := publish(1, "", body); next.Body.String() == first.Body.String() {
		t.Errorf("a publish without a key answered with the first offset: %s", next.Body)
	}

	if other := publish(1, "key-1", `{"event":"ping","data":{"n":2}}`); other.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(other.Body.String(), middleware.ErrIdempotencyKeyReused.Code()) {
		t.Errorf("the key with another body = %d %s, want 422 %s", other.Code, other.Body, middleware.ErrIdempotencyKeyReused.Code())
	}

	// Another user's key is another key.
	if theirs := publish(2, "key-1", body); theirs.Code != http.StatusCreated || theirs.Header().Get(middleware.IdempotencyReplayedHeader) != "" {
		t.Errorf("another user with the same key = %d, replayed %q; want a publish of their own", theirs.Code, theirs.Header().Get(middleware.IdempotencyReplayedHeader))
	}

	// A request that fails validation has no effect to remember.
	if invalid := publish(1, "key-2", `{"event":"","data":null}`); invalid.Code < http.StatusBadRequest || invalid.Code >= http.StatusInternalServerError {
		t.Fatalf("an invalid publish = %d, want a 4xx", invalid.Code)
	}
	if fixed := publish(1, "key-2", `{"event":"","data":null}`); fixed.Header().Get(middleware.IdempotencyReplayedHeader) != "" {
		t.Error("a refused request was replayed")
	}
}
