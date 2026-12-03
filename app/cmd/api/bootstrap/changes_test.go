package bootstrap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/auth"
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

// The routes that change the password and the address, through the real
// router: both ask for the current password, and a wrong one is a 400 that
// leaves the client signed in.
func TestAccountChangeRoutes(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	router := newRouter(newTestContainer(t, func(c *Container) {
		service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), c.JWT, time.Minute, time.Hour, 0)
		c.Handlers.Account = account.NewHandler(service)
	}))

	send := func(method, path, body, access string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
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

	status, body := send(http.MethodPost, "/v1/auth/register", `{"email":"ada@example.com","password":"correct horse"}`, "")
	if status != http.StatusCreated {
		t.Fatalf("register = %d %v, want 201", status, body)
	}
	tokens, _ := body["tokens"].(map[string]any)
	access, _ := tokens["access_token"].(string)

	status, body = send(http.MethodPost, "/v1/auth/password/change", `{"current_password":"a wrong guess","new_password":"a new passphrase"}`, access)
	if status != http.StatusBadRequest || body["code"] != account.ErrWrongPassword.Code() {
		t.Errorf("change the password with a wrong current one = %d %v, want 400 %s", status, body, account.ErrWrongPassword.Code())
	}
	if status, body = send(http.MethodPost, "/v1/auth/password/change", `{"current_password":"correct horse","new_password":"a new passphrase"}`, ""); status != http.StatusUnauthorized {
		t.Errorf("change the password without a token = %d %v, want 401", status, body)
	}
	if status, body = send(http.MethodPost, "/v1/auth/password/change", `{"current_password":"correct horse","new_password":"a new passphrase"}`, access); status != http.StatusNoContent {
		t.Fatalf("change the password = %d %v, want 204", status, body)
	}
	// The access token of the device that changed it still works.
	if status, body = send(http.MethodGet, "/v1/auth/user", "", access); status != http.StatusOK {
		t.Errorf("the signed-in user after the change = %d %v, want 200", status, body)
	}

	status, body = send(http.MethodPost, "/v1/auth/email/change", `{"current_password":"correct horse","email":"ada@new.example.com"}`, access)
	if status != http.StatusBadRequest || body["code"] != account.ErrWrongPassword.Code() {
		t.Errorf("change the address with the old password = %d %v, want 400 %s", status, body, account.ErrWrongPassword.Code())
	}
	if status, body = send(http.MethodPost, "/v1/auth/email/change", `{"current_password":"a new passphrase","email":"ada@new.example.com"}`, access); status != http.StatusNoContent {
		t.Fatalf("change the address = %d %v, want 204", status, body)
	}
	status, body = send(http.MethodGet, "/v1/auth/user", "", access)
	if status != http.StatusOK || body["email"] != "ada@example.com" || body["pending_email"] != "ada@new.example.com" {
		t.Errorf("the signed-in user = %d %v, want the old address in use and the new one waiting", status, body)
	}

	status, body = send(http.MethodPost, "/v1/auth/email/change/confirm", `{"token":"not-the-token"}`, access)
	if status != http.StatusBadRequest || body["code"] != auth.ErrInvalidOneTimeToken.Code() {
		t.Errorf("confirm with a token that was never issued = %d %v, want 400 %s", status, body, auth.ErrInvalidOneTimeToken.Code())
	}
	if status, body = send(http.MethodPost, "/v1/auth/email/change/confirm", `{"token":"not-the-token"}`, ""); status != http.StatusUnauthorized {
		t.Errorf("confirm without a session = %d %v, want 401", status, body)
	}

	// A request kept to be answered again is found by a hash of its body:
	// one that carries a password is refused before the password is read.
	for path, payload := range map[string]string{
		"/v1/auth/password/change": `{"current_password":"a new passphrase","new_password":"another passphrase"}`,
		"/v1/auth/email/change":    `{"current_password":"a new passphrase","email":"ada@other.example.com"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+access)
		req.Header.Set("Idempotency-Key", "retry-1")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), account.ErrIdempotencyKeyWithPassword.Code()) {
			t.Errorf("%s with an Idempotency-Key = %d %s, want 400 %s", path, rec.Code, rec.Body, account.ErrIdempotencyKeyWithPassword.Code())
		}
	}
	if status, body = send(http.MethodPost, "/v1/auth/login", `{"email":"ada@example.com","password":"a new passphrase"}`, ""); status != http.StatusOK {
		t.Errorf("sign in with the password from before the refused change = %d %v, want 200", status, body)
	}
}
