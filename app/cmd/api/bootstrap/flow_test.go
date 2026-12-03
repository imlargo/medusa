package bootstrap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/auth/password"
	"github.com/imlargo/medusa/postgres/events/eventstest"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/postgres/queue/queuetest"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/identity"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/token"
	"github.com/imlargo/medusa/app/internal/user"
)

// The account flow end to end, through the real router and middleware and a
// real database: register, sign in, read the signed-in user, and the error
// contract on the way. A route answers with the resource itself, so the
// session's fields are at the top of the body.
func TestAccountFlow(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}

	var accounts *account.Service
	router := newRouter(newTestContainer(t, func(c *Container) {
		// No reuse grace: a second use of a refresh token is a stolen one.
		service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), c.JWT, time.Minute, time.Hour, 0)
		c.Handlers.Account = account.NewHandler(service)
		c.Handlers.RequireVerifiedEmail = requireVerifiedEmail(service)
		accounts = service
	}))

	send := func(method, path, body, token string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		decoded := map[string]any{}
		if rec.Body.Len() == 0 {
			return rec.Code, decoded
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("%s %s: body is not JSON: %s", method, path, rec.Body)
		}
		return rec.Code, decoded
	}
	sendNoBody := func(method, path, body string) int {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}
	sendAs := func(method, path, token string) int {
		t.Helper()
		req := httptest.NewRequest(method, path, http.NoBody)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}
	// The password policy answers with its own code, before anything is stored.
	status, body := send(http.MethodPost, "/v1/auth/register", `{"email":"Ada@Example.com","password":"short"}`, "")
	if status != http.StatusBadRequest || body["code"] != password.ErrTooShort.Code() {
		t.Errorf("register with a short password = %d %v, want 400 %s", status, body, password.ErrTooShort.Code())
	}

	status, body = send(http.MethodPost, "/v1/auth/register", `{"email":"Ada@Example.com","password":"correct horse"}`, "")
	if status != http.StatusCreated {
		t.Fatalf("register = %d %v, want 201", status, body)
	}

	status, body = send(http.MethodPost, "/v1/auth/register", `{"email":"ada@example.com","password":"another passphrase"}`, "")
	if status != http.StatusConflict || body["code"] != user.ErrEmailTaken.Code() {
		t.Errorf("register again = %d %v, want 409 %s", status, body, user.ErrEmailTaken.Code())
	}

	// One account, one event: the rejected registration rolled its own back
	// with the insert it belonged to.
	if published := eventstest.Published[account.Registered](t, pool, account.EventRegistered); len(published) != 1 {
		t.Errorf("published %+v, want one %s event", published, account.EventRegistered)
	}

	status, body = send(http.MethodPost, "/v1/auth/login", `{"email":"ada@example.com","password":"wrong"}`, "")
	if status != http.StatusUnauthorized || body["code"] != account.ErrInvalidCredentials.Code() {
		t.Errorf("login with a wrong password = %d %v, want 401 %s", status, body, account.ErrInvalidCredentials.Code())
	}

	status, body = send(http.MethodPost, "/v1/auth/login", `{"email":"ADA@example.com","password":"correct horse"}`, "")
	if status != http.StatusOK {
		t.Fatalf("login = %d %v, want 200", status, body)
	}
	tokens, _ := body["tokens"].(map[string]any)
	access, _ := tokens["access_token"].(string)
	if access == "" {
		t.Fatalf("login tokens = %v, want an access token", tokens)
	}

	status, body = send(http.MethodGet, "/v1/auth/user", "", access)
	if status != http.StatusOK || body["email"] != "ada@example.com" {
		t.Errorf("me = %d %v, want 200 for ada@example.com", status, body)
	}

	// The address is not verified yet: the account reads, and does not write.
	if body["email_verified_at"] != nil {
		t.Errorf("me = %v, want no verification date on a new account", body)
	}
	userID, _ := body["id"].(float64)
	const event = `{"event":"ping","data":{"n":1}}`
	status, body = send(http.MethodPost, "/v1/events/publish", event, access)
	if status != http.StatusForbidden || body["code"] != account.ErrEmailNotVerified.Code() {
		t.Errorf("publish before the address is verified = %d %v, want 403 %s", status, body, account.ErrEmailNotVerified.Code())
	}

	// Asking for the link again is one job, however often it is asked.
	for range 2 {
		if status := sendAs(http.MethodPost, "/v1/auth/email/verification", access); status != http.StatusNoContent {
			t.Errorf("send the verification again = %d, want 204", status)
		}
	}
	if asked := queuetest.Enqueued[account.EmailVerificationJob](t, pool, account.KindEmailVerification.Name); len(asked) == 0 || len(asked) > 2 {
		t.Errorf("enqueued %+v, want one verification job per interval", asked)
	}

	// The link's token, as the mail would carry it. It verifies the address
	// of the account that is signed in, once, and the same access token
	// then writes. Without a session it verifies nothing and stays good.
	_, verification, err := accounts.IssueEmailVerification(t.Context(), int64(userID))
	if err != nil {
		t.Fatalf("IssueEmailVerification() = %v", err)
	}
	status, body = send(http.MethodPost, "/v1/auth/email/verify", `{"token":"`+verification+`"}`, "")
	if status != http.StatusUnauthorized || body["code"] != medusa.ErrMissingCredentials.Code() {
		t.Errorf("verify without a session = %d %v, want 401 %s", status, body, medusa.ErrMissingCredentials.Code())
	}
	if status, body = send(http.MethodPost, "/v1/auth/email/verify", `{"token":"`+verification+`"}`, access); status != http.StatusNoContent {
		t.Fatalf("verify the address = %d %v, want 204", status, body)
	}
	status, body = send(http.MethodPost, "/v1/auth/email/verify", `{"token":"`+verification+`"}`, access)
	if status != http.StatusBadRequest || body["code"] != auth.ErrInvalidOneTimeToken.Code() {
		t.Errorf("verify with a used link = %d %v, want 400 %s", status, body, auth.ErrInvalidOneTimeToken.Code())
	}
	status, body = send(http.MethodGet, "/v1/auth/user", "", access)
	if status != http.StatusOK || body["email_verified_at"] == nil {
		t.Errorf("me after the verification = %d %v, want a verification date", status, body)
	}
	if status, body = send(http.MethodPost, "/v1/events/publish", event, access); status != http.StatusCreated {
		t.Errorf("publish with a verified address = %d %v, want 201", status, body)
	}

	// A refresh token is not an access token: it opens nothing by itself.
	refresh, _ := tokens["refresh_token"].(string)
	if status, _ = send(http.MethodGet, "/v1/auth/user", "", refresh); status != http.StatusUnauthorized {
		t.Errorf("me with the refresh token as bearer = %d, want 401", status)
	}

	status, body = send(http.MethodPost, "/v1/auth/refresh", `{"refresh_token":"`+refresh+`"}`, "")
	if status != http.StatusOK {
		t.Fatalf("refresh = %d %v, want 200", status, body)
	}
	rotated, _ := body["refresh_token"].(string)
	newAccess, _ := body["access_token"].(string)
	if rotated == "" || rotated == refresh {
		t.Errorf("refresh returned %q, want a new refresh token", rotated)
	}
	if status, _ = send(http.MethodGet, "/v1/auth/user", "", newAccess); status != http.StatusOK {
		t.Errorf("me with the refreshed access token = %d, want 200", status)
	}

	// The old refresh token was copied, as far as the server can tell: it is
	// refused, and the session it belonged to ends.
	status, body = send(http.MethodPost, "/v1/auth/refresh", `{"refresh_token":"`+refresh+`"}`, "")
	if status != http.StatusUnauthorized || body["code"] != auth.ErrInvalidRefreshToken.Code() {
		t.Errorf("refresh with a used token = %d %v, want 401 %s", status, body, auth.ErrInvalidRefreshToken.Code())
	}
	if status, _ = send(http.MethodPost, "/v1/auth/refresh", `{"refresh_token":"`+rotated+`"}`, ""); status != http.StatusUnauthorized {
		t.Errorf("refresh with the session's current token after a reuse = %d, want 401", status)
	}

	// Signing out ends a fresh session, and is safe to repeat.
	_, body = send(http.MethodPost, "/v1/auth/login", `{"email":"ada@example.com","password":"correct horse"}`, "")
	tokens, _ = body["tokens"].(map[string]any)
	refresh, _ = tokens["refresh_token"].(string)
	for range 2 {
		if status := sendNoBody(http.MethodPost, "/v1/auth/logout", `{"refresh_token":"`+refresh+`"}`); status != http.StatusNoContent {
			t.Errorf("logout = %d, want 204", status)
		}
	}
	if status, _ = send(http.MethodPost, "/v1/auth/refresh", `{"refresh_token":"`+refresh+`"}`, ""); status != http.StatusUnauthorized {
		t.Errorf("refresh after logout = %d, want 401", status)
	}

	// Asking for a reset answers the same for an account and for nobody,
	// and each becomes one job: the lookup is the job's.
	for _, email := range []string{"ada@example.com", "nobody@example.com"} {
		if status := sendNoBody(http.MethodPost, "/v1/auth/password/forgot", `{"email":"`+email+`"}`); status != http.StatusNoContent {
			t.Errorf("forgot the password of %s = %d, want 204", email, status)
		}
	}
	if asked := queuetest.Enqueued[account.PasswordResetJob](t, pool, account.KindPasswordReset.Name); len(asked) != 2 {
		t.Errorf("enqueued %+v, want one reset job per address", asked)
	}

	// The policy is the client's to fix first; then the token decides.
	status, body = send(http.MethodPost, "/v1/auth/password/reset", `{"token":"not-a-token","password":"short"}`, "")
	if status != http.StatusBadRequest || body["code"] != password.ErrTooShort.Code() {
		t.Errorf("reset with a short password = %d %v, want 400 %s", status, body, password.ErrTooShort.Code())
	}
	status, body = send(http.MethodPost, "/v1/auth/password/reset", `{"token":"not-a-token","password":"a brand new passphrase"}`, "")
	if status != http.StatusBadRequest || body["code"] != auth.ErrInvalidOneTimeToken.Code() {
		t.Errorf("reset with an unknown token = %d %v, want 400 %s", status, body, auth.ErrInvalidOneTimeToken.Code())
	}
}
