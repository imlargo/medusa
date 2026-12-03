package bootstrap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/auth/oidc"
	"github.com/imlargo/medusa/auth/oidc/oidctest"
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

const (
	testProvider = "example"
	testLanding  = "https://app.example.com/auth/callback"
	startPath    = "/v1/auth/providers/" + testProvider + "/start"
	callbackPath = "/v1/auth/providers/" + testProvider + "/callback"
)

// browser is one browser going through a sign-in: it keeps the cookies it
// is given and sends them back, as a browser does.
type browser struct {
	t       *testing.T
	router  *gin.Engine
	cookies map[string]*http.Cookie
}

func newBrowser(t *testing.T, router *gin.Engine) *browser {
	return &browser{t: t, router: router, cookies: map[string]*http.Cookie{}}
}

// visit navigates to target and returns where the browser is sent next.
func (b *browser) visit(target string) *url.URL {
	b.t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
	for _, cookie := range b.cookies {
		if strings.HasPrefix(req.URL.Path, cookie.Path) {
			req.AddCookie(cookie)
		}
	}
	rec := httptest.NewRecorder()
	b.router.ServeHTTP(rec, req)

	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusFound {
		b.t.Fatalf("GET %s = %d %s, want a redirect", target, res.StatusCode, rec.Body)
	}
	if got := res.Header.Get("Cache-Control"); got != "no-store" {
		b.t.Errorf("GET %s has Cache-Control %q, want no-store: the redirect carries a secret", target, got)
	}
	for _, cookie := range res.Cookies() {
		if cookie.MaxAge < 0 {
			delete(b.cookies, cookie.Name)
			continue
		}
		b.cookies[cookie.Name] = cookie
	}

	next, err := res.Location()
	if err != nil {
		b.t.Fatalf("GET %s redirects nowhere: %v", target, err)
	}
	return next
}

// landed reads what the frontend finds in the fragment it is sent to.
func landed(t *testing.T, at *url.URL) url.Values {
	t.Helper()
	if got := at.Scheme + "://" + at.Host + at.Path; got != testLanding {
		t.Fatalf("the browser ends on %q, want the frontend's page %q", at, testLanding)
	}
	if at.RawQuery != "" {
		t.Errorf("the landing URL %q has a query, want everything in the fragment: a query reaches servers and logs", at)
	}
	result, err := url.ParseQuery(at.Fragment)
	if err != nil {
		t.Fatalf("the fragment of %q is not a query: %v", at, err)
	}
	return result
}

// signInAt takes a browser through a whole sign-in at the provider as
// who, and returns the code it lands with.
func signInAt(t *testing.T, router *gin.Engine, issuer *oidctest.Issuer, who oidctest.User) string {
	t.Helper()
	b := newBrowser(t, router)
	back := issuer.SignIn(b.visit(startPath).String(), who)
	result := landed(t, b.visit(callbackPath+"?"+back.Encode()))
	if result.Get("error") != "" || result.Get("code") == "" || result.Get("provider") != testProvider {
		t.Fatalf("the sign-in landed with %v, want a code and the provider", result)
	}
	return result.Get("code")
}

// The sign-in at a provider through the real router: the browser's part,
// the code the frontend trades, and who ends up signed in.
func TestSignInAtAProvider(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	issuer := oidctest.New(t)
	provider, err := oidc.New(testProvider, issuer.URL(), oidc.Config{
		ClientID:     "the-app",
		ClientSecret: "the-secret",
		RedirectURL:  "https://api.example.com" + callbackPath,
	})
	if err != nil {
		t.Fatalf("oidc.New() = %v", err)
	}

	users := user.NewRepository(pool)
	router := newRouter(newTestContainer(t, func(c *Container) {
		service := account.NewService(store.New(pool), users, session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), c.JWT, time.Minute, time.Hour, 0)
		c.Handlers.Account = account.NewHandler(service)
		c.Handlers.Providers = account.NewProviderHandler(service, []*oidc.Provider{provider}, auth.NewMemoryTicketStore(), c.Logger, testLanding, true)
	}))

	send := func(path, body, access string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		decoded := map[string]any{}
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("POST %s: body is not JSON: %s", path, rec.Body)
			}
		}
		return rec.Code, decoded
	}
	exchange := func(code string) (int, map[string]any) {
		t.Helper()
		return send("/v1/auth/providers/exchange", `{"code":"`+code+`"}`, "")
	}
	userID := func(session map[string]any) float64 {
		t.Helper()
		account, _ := session["user"].(map[string]any)
		id, _ := account["id"].(float64)
		if id == 0 {
			t.Fatalf("the session %v names no user", session)
		}
		return id
	}

	grace := oidctest.User{Subject: "grace", Email: "grace@example.com", EmailVerified: true}

	t.Run("the browser is tied to its sign-in by a cookie", func(t *testing.T) {
		b := newBrowser(t, router)
		atProvider := b.visit(startPath)

		cookie := b.cookies["signin_flow"]
		if cookie == nil || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/v1/auth/providers" {
			t.Fatalf("the sign-in cookie = %+v, want HttpOnly, Secure, SameSite=Lax, for the provider routes only", cookie)
		}
		if strings.Contains(atProvider.String(), cookie.Value) {
			t.Error("the URL the browser is sent to carries the cookie's value")
		}
		back := issuer.SignIn(atProvider.String(), grace)

		// Someone who got hold of the callback URL, in a browser that did
		// not start the sign-in, finishes nothing.
		thief := newBrowser(t, router)
		if result := landed(t, thief.visit(callbackPath+"?"+back.Encode())); result.Get("error") != oidc.ErrInvalidCallback.Code() || result.Get("code") != "" {
			t.Errorf("a callback from another browser landed with %v, want %s", result, oidc.ErrInvalidCallback.Code())
		}

		result := landed(t, b.visit(callbackPath+"?"+back.Encode()))
		if result.Get("code") == "" {
			t.Fatalf("the browser that started the sign-in landed with %v, want a code", result)
		}
		if len(b.cookies) != 0 {
			t.Errorf("the browser still holds %v after the callback, want the cookie gone", b.cookies)
		}

		// The flow is read once: the same callback again finds nothing.
		b.cookies["signin_flow"] = cookie
		if result := landed(t, b.visit(callbackPath+"?"+back.Encode())); result.Get("error") != oidc.ErrInvalidCallback.Code() {
			t.Errorf("the same callback a second time landed with %v, want %s", result, oidc.ErrInvalidCallback.Code())
		}
	})

	t.Run("the code is traded once for a session", func(t *testing.T) {
		code := signInAt(t, router, issuer, grace)

		status, signedIn := exchange(code)
		if status != http.StatusOK {
			t.Fatalf("exchange = %d %v, want 200", status, signedIn)
		}
		tokens, _ := signedIn["tokens"].(map[string]any)
		if tokens["access_token"] == "" || tokens["refresh_token"] == "" {
			t.Errorf("exchange = %v, want an access token and a refresh token", signedIn)
		}
		account, _ := signedIn["user"].(map[string]any)
		if account["email"] != "grace@example.com" || account["email_verified_at"] == nil {
			t.Errorf("exchange signed in %v, want a new account for grace@example.com, verified", account)
		}

		if status, body := exchange(code); status != http.StatusBadRequest || body["code"] != "account.invalid_sign_in_code" {
			t.Errorf("exchange of a used code = %d %v, want 400 account.invalid_sign_in_code", status, body)
		}
		if status, body := exchange("made-up"); status != http.StatusBadRequest || body["code"] != "account.invalid_sign_in_code" {
			t.Errorf("exchange of a code nobody issued = %d %v, want 400 account.invalid_sign_in_code", status, body)
		}

		// The next sign-in of the same provider account is the same user.
		_, again := exchange(signInAt(t, router, issuer, grace))
		if userID(again) != userID(signedIn) {
			t.Errorf("a second sign-in is user %v, want %v again", userID(again), userID(signedIn))
		}
	})

	t.Run("a sign-in that does not complete lands with its error", func(t *testing.T) {
		b := newBrowser(t, router)
		declined := issuer.Decline(b.visit(startPath).String())
		if result := landed(t, b.visit(callbackPath+"?"+declined.Encode())); result.Get("error") != oidc.ErrSignInRefused.Code() {
			t.Errorf("a declined sign-in landed with %v, want %s", result, oidc.ErrSignInRefused.Code())
		}

		unknown := newBrowser(t, router)
		if result := landed(t, unknown.visit("/v1/auth/providers/nobody/start")); result.Get("error") != "account.provider_unknown" || result.Get("provider") != "nobody" {
			t.Errorf("a provider the app does not have landed with %v, want account.provider_unknown", result)
		}
		if len(unknown.cookies) != 0 {
			t.Errorf("a sign-in that did not start left the cookies %v", unknown.cookies)
		}
	})

	t.Run("an account that is not linked is signed in to first, and linked from there", func(t *testing.T) {
		status, registered := send("/v1/auth/register", `{"email":"ada@example.com","password":"correct horse"}`, "")
		if status != http.StatusCreated {
			t.Fatalf("register = %d %v, want 201", status, registered)
		}
		tokens, _ := registered["tokens"].(map[string]any)
		access, _ := tokens["access_token"].(string)
		ada := oidctest.User{Subject: "ada", Email: "ada@example.com", EmailVerified: true}

		// The account never verified its address: the provider's word for
		// the address does not open it.
		if status, body := exchange(signInAt(t, router, issuer, ada)); status != http.StatusConflict || body["code"] != "account.provider_not_linked" {
			t.Errorf("exchange for an account with an unverified address = %d %v, want 409 account.provider_not_linked", status, body)
		}
		// Nor does an address the provider did not check, for anyone.
		unchecked := oidctest.User{Subject: "eve", Email: "ada@example.com"}
		if status, body := exchange(signInAt(t, router, issuer, unchecked)); status != http.StatusForbidden || body["code"] != "account.provider_email_unverified" {
			t.Errorf("exchange with an email the provider did not verify = %d %v, want 403 account.provider_email_unverified", status, body)
		}

		link := func(code, access string) (int, map[string]any) {
			t.Helper()
			return send("/v1/auth/providers/link", `{"code":"`+code+`"}`, access)
		}
		code := signInAt(t, router, issuer, ada)
		if status, _ := link(code, ""); status != http.StatusUnauthorized {
			t.Errorf("link without a session = %d, want 401", status)
		}
		if status, body := link(code, access); status != http.StatusNoContent {
			t.Fatalf("link = %d %v, want 204", status, body)
		}
		if status, body := link(code, access); status != http.StatusBadRequest || body["code"] != "account.invalid_sign_in_code" {
			t.Errorf("link with a used code = %d %v, want 400 account.invalid_sign_in_code", status, body)
		}

		status, signedIn := exchange(signInAt(t, router, issuer, ada))
		if status != http.StatusOK || userID(signedIn) != userID(registered) {
			t.Errorf("exchange after the link = %d %v, want the account that linked it", status, signedIn)
		}

		// Someone else's session does not take the provider account over.
		_, other := send("/v1/auth/register", `{"email":"eve@example.com","password":"another passphrase"}`, "")
		otherTokens, _ := other["tokens"].(map[string]any)
		otherAccess, _ := otherTokens["access_token"].(string)
		if status, body := link(signInAt(t, router, issuer, ada), otherAccess); status != http.StatusConflict || body["code"] != "account.provider_account_taken" {
			t.Errorf("link of an account that signs in to someone else = %d %v, want 409 account.provider_account_taken", status, body)
		}
	})
}

// With no provider configured the routes are still there, and say so.
func TestSignInRoutesWithoutProviders(t *testing.T) {
	router := newRouter(newTestContainer(t, func(c *Container) {
		c.Handlers.Providers = account.NewProviderHandler(nil, nil, auth.NewMemoryTicketStore(), c.Logger, testLanding, true)
	}))

	b := newBrowser(t, router)
	for _, path := range []string{"/v1/auth/providers/google/start", "/v1/auth/providers/google/callback?state=s&code=c"} {
		if result := landed(t, b.visit(path)); result.Get("error") != "account.provider_unknown" {
			t.Errorf("GET %s landed with %v, want account.provider_unknown", path, result)
		}
	}
}
