package bootstrap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/identity"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/token"
	"github.com/imlargo/medusa/app/internal/user"
)

// The session routes through the real router: a sign-in is listed with the
// client it came from, the request's own session is marked, and ending the
// others leaves it.
func TestSessionRoutes(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	router := newRouter(newTestContainer(t, func(c *Container) {
		service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), c.JWT, time.Minute, time.Hour, 0)
		c.Handlers.Account = account.NewHandler(service)
	}))

	send := func(method, path, body, access, userAgent string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", userAgent)
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		decoded := map[string]any{}
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("%s %s: body is not JSON: %s", method, path, rec.Body)
			}
		}
		return rec.Code, decoded
	}
	accessOf := func(body map[string]any) string {
		t.Helper()
		tokens, _ := body["tokens"].(map[string]any)
		access, _ := tokens["access_token"].(string)
		if access == "" {
			t.Fatalf("the answer %v has no access token", body)
		}
		return access
	}

	const credentials = `{"email":"ada@example.com","password":"correct horse"}`
	status, body := send(http.MethodPost, "/v1/auth/register", credentials, "", "phone")
	if status != http.StatusCreated {
		t.Fatalf("register = %d %v, want 201", status, body)
	}
	phone := accessOf(body)
	status, body = send(http.MethodPost, "/v1/auth/login", credentials, "", "laptop")
	if status != http.StatusOK {
		t.Fatalf("login = %d %v, want 200", status, body)
	}
	laptop := accessOf(body)

	status, body = send(http.MethodGet, "/v1/auth/sessions", "", laptop, "laptop")
	items, _ := body["items"].([]any)
	if status != http.StatusOK || len(items) != 2 {
		t.Fatalf("sessions = %d %v, want 200 with two", status, body)
	}
	var other string
	for _, item := range items {
		one, _ := item.(map[string]any)
		id, _ := one["id"].(string)
		switch one["user_agent"] {
		case "laptop":
			if one["current"] != true {
				t.Errorf("the laptop's session = %v, want it marked as current", one)
			}
		case "phone":
			other = id
			if one["current"] != false {
				t.Errorf("the phone's session = %v, want it not marked", one)
			}
		default:
			t.Errorf("session = %v, want the phone's or the laptop's", one)
		}
	}

	if status, body = send(http.MethodDelete, "/v1/auth/sessions/not-a-session", "", laptop, "laptop"); status != http.StatusNotFound || body["code"] != session.ErrNotFound.Code() {
		t.Errorf("end a session the user does not have = %d %v, want 404 %s", status, body, session.ErrNotFound.Code())
	}
	if status, body = send(http.MethodDelete, "/v1/auth/sessions", "", laptop, "laptop"); status != http.StatusNoContent {
		t.Errorf("end the other sessions = %d %v, want 204", status, body)
	}
	if status, body = send(http.MethodDelete, "/v1/auth/sessions/"+other, "", laptop, "laptop"); status != http.StatusNotFound {
		t.Errorf("end the phone's session again = %d %v, want 404: it was ended with the others", status, body)
	}

	status, body = send(http.MethodGet, "/v1/auth/sessions", "", phone, "phone")
	items, _ = body["items"].([]any)
	// The phone's access token works until it expires; its session is gone.
	if status != http.StatusOK || len(items) != 1 {
		t.Errorf("sessions = %d %v, want only the laptop's left", status, body)
	}
}
