package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/imlargo/medusa/auth/oidc/oidctest"
)

const (
	clientID    = "the-client"
	redirectURL = "https://api.example.com/callback"
)

// ada is the user most tests sign in.
var ada = oidctest.User{Email: "ada@example.com", EmailVerified: true, Name: "Ada Lovelace"}

func newProviderOn(t *testing.T, iss *oidctest.Issuer, opts ...Option) *Provider {
	t.Helper()
	p, err := New("example", iss.URL(), Config{ClientID: clientID, ClientSecret: "the-secret", RedirectURL: redirectURL}, opts...)
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	return p
}

// begin starts a sign-in that has to start.
func begin(t *testing.T, p *Provider) (string, Flow) {
	t.Helper()
	redirect, flow, err := p.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin() = %v", err)
	}
	return redirect, flow
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func TestASignInReturnsWhoTheProviderSaysSignedIn(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	p := newProviderOn(t, iss)

	redirect, flow := begin(t, p)
	if flow.State == "" || flow.Nonce == "" || flow.Verifier == "" {
		t.Fatalf("Begin() flow = %+v, want a state, a nonce and a verifier", flow)
	}
	if strings.Contains(redirect, flow.Verifier) {
		t.Error("the redirect carries the PKCE verifier, want only its hash")
	}
	sent, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	if query := sent.Query(); query.Get("client_id") != clientID || query.Get("redirect_uri") != redirectURL || query.Get("state") != flow.State || query.Get("nonce") != flow.Nonce {
		t.Errorf("the redirect %q does not carry the client, the redirect URL, the state and the nonce of the flow", redirect)
	}

	got, err := p.Finish(t.Context(), flow, iss.SignIn(redirect, ada))
	if err != nil {
		t.Fatalf("Finish() = %v", err)
	}
	want := Identity{Provider: "example", Subject: "user-1", Email: "ada@example.com", EmailVerified: true, Name: "Ada Lovelace"}
	if got != want {
		t.Errorf("Finish() = %+v, want %+v", got, want)
	}

	_, other := begin(t, p)
	if other.State == flow.State || other.Nonce == flow.Nonce || other.Verifier == flow.Verifier {
		t.Error("two sign-ins share a state, a nonce or a verifier, want each its own")
	}
}

// A flow is stored between two requests: it has to survive that.
func TestAFlowSurvivesBeingStored(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	p := newProviderOn(t, iss)

	redirect, flow := begin(t, p)
	stored, err := json.Marshal(flow)
	if err != nil {
		t.Fatal(err)
	}
	var loaded Flow
	if err := json.Unmarshal(stored, &loaded); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Finish(t.Context(), loaded, iss.SignIn(redirect, ada)); err != nil {
		t.Errorf("Finish() with a flow that was stored and loaded = %v", err)
	}
}

func TestFinishRefusesACallbackThatIsNotTheFlows(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	p := newProviderOn(t, iss)

	redirect, flow := begin(t, p)
	callback := iss.SignIn(redirect, ada)
	_, another := begin(t, p)

	tests := []struct {
		name     string
		flow     Flow
		callback url.Values
		want     error
	}{
		{"the state of another flow", another, callback, ErrInvalidCallback},
		{"no state", flow, url.Values{"code": callback["code"]}, ErrInvalidCallback},
		{"no code", flow, url.Values{"state": callback["state"]}, ErrInvalidCallback},
		{"an empty flow", Flow{}, url.Values{"state": {""}, "code": callback["code"]}, ErrInvalidCallback},
		{"the flow of another provider", Flow{Provider: "another", State: flow.State, Nonce: flow.Nonce, Verifier: flow.Verifier}, callback, ErrInvalidCallback},
		{"the user declined", flow, iss.Decline(redirect), ErrSignInRefused},
		// RFC 6749, 4.1.2.1: the provider failed, nobody refused anything.
		{"the provider says it failed", flow, url.Values{"state": callback["state"], "error": {"server_error"}}, ErrProviderUnavailable},
		{"the provider says it is busy", flow, url.Values{"state": callback["state"], "error": {"temporarily_unavailable"}}, ErrProviderUnavailable},
		// Without the state, an error in the query proves nothing: anyone
		// can send it.
		{"an error with no state", flow, url.Values{"error": {"access_denied"}}, ErrInvalidCallback},
	}
	for _, tt := range tests {
		if _, err := p.Finish(t.Context(), tt.flow, tt.callback); !errors.Is(err, tt.want) {
			t.Errorf("%s: Finish() = %v, want %v", tt.name, err, tt.want)
		}
	}
	if got := iss.Exchanges(); got != 0 {
		t.Errorf("the provider was called %d times for callbacks that were refused, want none", got)
	}
}

// The code is worth nothing without the verifier of the flow that asked
// for it: someone who intercepts the callback cannot finish the sign-in.
func TestACodeIsOnlyExchangedWithItsVerifier(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	p := newProviderOn(t, iss)

	redirect, flow := begin(t, p)
	callback := iss.SignIn(redirect, ada)

	stolen := flow
	stolen.Verifier = "a-verifier-the-thief-made-up-0123456789abcdef"
	if _, err := p.Finish(t.Context(), stolen, callback); !errors.Is(err, ErrSignInFailed) {
		t.Errorf("Finish() with another verifier = %v, want ErrSignInFailed", err)
	}
}

func TestFinishRefusesAnIDTokenThatDoesNotVerify(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		claims map[string]any
		forged bool
	}{
		{name: "for another sign-in", claims: map[string]any{"nonce": "the-nonce-of-another-sign-in"}},
		{name: "for another application", claims: map[string]any{"aud": "another-client"}},
		{name: "from another issuer", claims: map[string]any{"iss": "https://evil.example.com"}},
		{name: "expired", claims: map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}},
		{name: "without a subject", claims: map[string]any{"sub": ""}},
		{name: "signed with a key the issuer does not publish", forged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := oidctest.New(t)
			p := newProviderOn(t, iss)
			if tt.forged {
				iss.ForgeSignatures()
			}

			redirect, flow := begin(t, p)
			user := ada
			user.Claims = tt.claims
			if got, err := p.Finish(t.Context(), flow, iss.SignIn(redirect, user)); !errors.Is(err, ErrSignInFailed) {
				t.Errorf("Finish() = %+v, %v, want ErrSignInFailed", got, err)
			}
		})
	}
}

func TestAnEmailIsVerifiedOnlyWhenTheProviderSaysSo(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		claim    any
		verified bool
	}{
		{"true", true, true},
		{"the string true", "true", true},
		{"false", false, false},
		{"the string false", "false", false},
		{"missing", nil, false},
		{"something else", 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := oidctest.New(t)
			p := newProviderOn(t, iss)

			redirect, flow := begin(t, p)
			user := oidctest.User{Email: "ada@example.com", Claims: map[string]any{"email_verified": tt.claim}}
			got, err := p.Finish(t.Context(), flow, iss.SignIn(redirect, user))
			if err != nil {
				t.Fatalf("Finish() = %v", err)
			}
			if got.EmailVerified != tt.verified {
				t.Errorf("EmailVerified = %v with email_verified %v, want %v", got.EmailVerified, tt.claim, tt.verified)
			}
		})
	}

	t.Run("no email", func(t *testing.T) {
		t.Parallel()
		iss := oidctest.New(t)
		p := newProviderOn(t, iss)

		redirect, flow := begin(t, p)
		got, err := p.Finish(t.Context(), flow, iss.SignIn(redirect, oidctest.User{EmailVerified: true}))
		if err != nil || got.Email != "" || got.EmailVerified {
			t.Errorf("Finish() = %+v, %v, want no email and nothing verified", got, err)
		}
	})
}

// Entra lets an administrator set any email on a user: the address counts
// as verified only with the claim that says its domain was.
func TestMicrosoftVerifiesAnEmailByItsDomainClaim(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		claims   map[string]any
		verified bool
	}{
		{"with the domain verified", map[string]any{"xms_edov": true}, true},
		{"without the claim", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := oidctest.New(t)
			verified := func(claims idClaims) bool { return bool(claims.DomainVerified) }
			p, err := newDiscovered(NameMicrosoft, iss.URL(), Config{ClientID: clientID, RedirectURL: redirectURL}, verified, nil)
			if err != nil {
				t.Fatalf("newDiscovered() = %v", err)
			}

			redirect, flow := begin(t, p)
			// An email_verified that says true proves nothing here.
			user := oidctest.User{Email: "ada@example.com", EmailVerified: true, Claims: tt.claims}
			got, err := p.Finish(t.Context(), flow, iss.SignIn(redirect, user))
			if err != nil || got.Provider != NameMicrosoft || got.EmailVerified != tt.verified {
				t.Errorf("Finish() = %+v, %v, want EmailVerified %v", got, err, tt.verified)
			}
		})
	}

	// Entra names the issuer by the tenant's ID whatever the URL said: a
	// domain or a shared endpoint would fail every sign-in.
	for _, tenant := range []string{"", "common", "Organizations", "consumers", "contoso.onmicrosoft.com", "72f988bf-86f1-41af-91ab-2d7cd011db4", "72f988bf-86f1-41af-91ab-2d7cd011db4g", "72f988bf/86f1-41af-91ab-2d7cd011db47"} {
		if _, err := Microsoft(tenant, Config{ClientID: clientID, RedirectURL: redirectURL}); err == nil {
			t.Errorf("Microsoft(%q) = nil, want it refused: only the ID of one tenant names an issuer that can be checked", tenant)
		}
	}
	p, err := Microsoft("72F988BF-86F1-41AF-91AB-2D7CD011DB47", Config{ClientID: clientID, RedirectURL: redirectURL})
	if err != nil {
		t.Fatalf("Microsoft() with the ID of a tenant = %v", err)
	}
	if want := "https://login.microsoftonline.com/72f988bf-86f1-41af-91ab-2d7cd011db47/v2.0"; p.issuer != want {
		t.Errorf("Microsoft() asks the issuer %q, want %q", p.issuer, want)
	}
}

func TestAProviderThatDoesNotAnswerIsUnavailable(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	p := newProviderOn(t, iss)

	redirect, flow := begin(t, p)
	callback := iss.SignIn(redirect, ada)
	iss.Close()

	if _, err := p.Finish(t.Context(), flow, callback); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("Finish() with the provider down = %v, want ErrProviderUnavailable", err)
	}
}

// failing answers every request to the token endpoint with a 503, as a
// provider that is up and failing does.
type failing struct{}

func (failing) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost {
		return http.DefaultTransport.RoundTrip(r)
	}
	return &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":"temporarily_unavailable"}`)),
		Request:    r,
	}, nil
}

// A provider that answers that it failed did not say no to the sign-in:
// the user is told to try again, not that the sign-in was refused.
func TestAProviderThatFailsIsUnavailable(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	p := newProviderOn(t, iss, WithHTTPClient(&http.Client{Transport: failing{}, Timeout: DefaultTimeout}))

	redirect, flow := begin(t, p)
	if _, err := p.Finish(t.Context(), flow, iss.SignIn(redirect, ada)); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("Finish() with a token endpoint that answers 503 = %v, want ErrProviderUnavailable", err)
	}
}

// The first sign-in discovers the issuer for all of them. A browser that
// hangs up during it must not count as an issuer that is down.
func TestARequestThatIsCanceledDoesNotFailTheDiscovery(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	p := newProviderOn(t, iss)

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := p.Begin(gone); err != nil {
		t.Fatalf("Begin() from a request that was canceled = %v, want the issuer discovered anyway", err)
	}
	redirect, flow := begin(t, p)
	if _, err := p.Finish(t.Context(), flow, iss.SignIn(redirect, ada)); err != nil {
		t.Errorf("Finish() after it = %v", err)
	}
}

// outage is a network that is down until it is told otherwise.
type outage struct {
	down  atomic.Bool
	calls atomic.Int64
}

func (o *outage) RoundTrip(r *http.Request) (*http.Response, error) {
	o.calls.Add(1)
	if o.down.Load() {
		return nil, errors.New("the network is down")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Building a provider calls nobody, so an issuer that is down when the
// process starts costs the sign-ins made meanwhile and nothing else.
func TestAnIssuerThatIsDownIsDiscoveredWhenItIsBack(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	network := &outage{}
	network.down.Store(true)

	p := newProviderOn(t, iss, WithHTTPClient(&http.Client{Transport: network, Timeout: DefaultTimeout}))
	if got := network.calls.Load(); got != 0 {
		t.Fatalf("New() made %d calls, want none", got)
	}

	if _, _, err := p.Begin(t.Context()); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("Begin() with the issuer down = %v, want ErrProviderUnavailable", err)
	}
	// Inside the retry interval the issuer is not asked again.
	asked := network.calls.Load()
	if _, _, err := p.Begin(t.Context()); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("Begin() right after a failed discovery = %v, want ErrProviderUnavailable", err)
	}
	if got := network.calls.Load(); got != asked {
		t.Errorf("the issuer was asked %d more times inside the retry interval, want none", got-asked)
	}

	network.down.Store(false)
	p.retry = 0
	redirect, flow := begin(t, p)
	if _, err := p.Finish(t.Context(), flow, iss.SignIn(redirect, ada)); err != nil {
		t.Errorf("Finish() once the issuer is back = %v", err)
	}

	// Discovered once: the sign-ins after it do not ask again.
	asked = network.calls.Load()
	begin(t, p)
	if got := network.calls.Load(); got != asked {
		t.Errorf("a sign-in after discovery made %d calls to start, want none", got-asked)
	}
}

// A configuration that names another issuer than the one asked for is a
// wiring mistake no retry fixes: the cause says so in the log.
func TestAnIssuerThatNamesAnotherOneIsUnavailable(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	// The same server, written another way than it names itself.
	p, err := New("example", iss.URL()+"/", Config{ClientID: clientID, RedirectURL: redirectURL})
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	if _, _, err := p.Begin(t.Context()); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("Begin() = %v, want ErrProviderUnavailable", err)
	}
}

func TestNewRefusesWiringMistakes(t *testing.T) {
	t.Parallel()
	const issuer = "https://issuer.example.com"
	valid := Config{ClientID: clientID, RedirectURL: redirectURL}

	tests := []struct {
		name     string
		provider string
		issuer   string
		cfg      Config
		opts     []Option
	}{
		{"no name", "", issuer, valid, nil},
		{"no issuer", "example", "", valid, nil},
		{"an issuer that is not a URL", "example", "issuer.example.com", valid, nil},
		{"no client ID", "example", issuer, Config{RedirectURL: redirectURL}, nil},
		{"no redirect URL", "example", issuer, Config{ClientID: clientID}, nil},
		{"a relative redirect URL", "example", issuer, Config{ClientID: clientID, RedirectURL: "/callback"}, nil},
		{"a nil HTTP client", "example", issuer, valid, []Option{WithHTTPClient(nil)}},
	}
	for _, tt := range tests {
		if _, err := New(tt.provider, tt.issuer, tt.cfg, tt.opts...); err == nil {
			t.Errorf("%s: New() = nil, want an error", tt.name)
		}
	}
}

func TestScopesTheApplicationAddsAreAskedForOnce(t *testing.T) {
	t.Parallel()
	iss := oidctest.New(t)
	p, err := New("example", iss.URL(), Config{ClientID: clientID, RedirectURL: redirectURL, Scopes: []string{"email", "groups", ""}})
	if err != nil {
		t.Fatalf("New() = %v", err)
	}

	redirect, _ := begin(t, p)
	sent, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sent.Query().Get("scope"), "openid email profile groups"; got != want {
		t.Errorf("scope = %q, want %q", got, want)
	}
}

// newGitHub is a provider on a GitHub for tests: its token endpoint and
// the two resources of its API a sign-in reads.
func newGitHub(t *testing.T, user map[string]any, emails []map[string]any) *Provider {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.PostForm.Get("code") != "the-code" || r.PostForm.Get("code_verifier") == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_verification_code"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "gho_token", "token_type": "bearer"})
	})
	authorized := func(next func(w http.ResponseWriter)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer gho_token" {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
				return
			}
			next(w)
		}
	}
	mux.HandleFunc("/user", authorized(func(w http.ResponseWriter) { writeJSON(w, http.StatusOK, user) }))
	mux.HandleFunc("/user/emails", authorized(func(w http.ResponseWriter) { writeJSON(w, http.StatusOK, emails) }))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	p, err := GitHub(Config{ClientID: clientID, ClientSecret: "the-secret", RedirectURL: redirectURL})
	if err != nil {
		t.Fatalf("GitHub() = %v", err)
	}
	p.oauth.Endpoint.AuthURL = server.URL + "/login/oauth/authorize"
	p.oauth.Endpoint.TokenURL = server.URL + "/login/oauth/access_token"
	p.identify = func(ctx context.Context, token *oauth2.Token) (Identity, error) {
		return p.githubIdentity(ctx, server.URL, token)
	}
	return p
}

func TestGitHubReturnsThePrimaryVerifiedEmail(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		user   map[string]any
		emails []map[string]any
		want   Identity
	}{
		{
			name: "a verified primary address",
			user: map[string]any{"id": 42, "login": "ada", "name": "Ada Lovelace"},
			emails: []map[string]any{
				{"email": "old@example.com", "primary": false, "verified": true},
				{"email": "ada@example.com", "primary": true, "verified": true},
			},
			want: Identity{Provider: NameGitHub, Subject: "42", Email: "ada@example.com", EmailVerified: true, Name: "Ada Lovelace"},
		},
		{
			name:   "a primary address nobody verified",
			user:   map[string]any{"id": 42, "login": "ada", "name": ""},
			emails: []map[string]any{{"email": "ada@example.com", "primary": true, "verified": false}},
			want:   Identity{Provider: NameGitHub, Subject: "42", Name: "ada"},
		},
		{
			name:   "no address",
			user:   map[string]any{"id": 42, "login": "ada"},
			emails: []map[string]any{},
			want:   Identity{Provider: NameGitHub, Subject: "42", Name: "ada"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := newGitHub(t, tt.user, tt.emails)

			redirect, flow := begin(t, p)
			sent, err := url.Parse(redirect)
			if err != nil {
				t.Fatal(err)
			}
			query := sent.Query()
			if flow.Nonce != "" || query.Get("nonce") != "" {
				t.Errorf("the flow has a nonce, want none: GitHub issues no ID token to carry it")
			}
			if query.Get("code_challenge") == "" || query.Get("code_challenge_method") != "S256" {
				t.Errorf("the redirect %q has no S256 PKCE challenge", redirect)
			}

			got, err := p.Finish(t.Context(), flow, url.Values{"state": {flow.State}, "code": {"the-code"}})
			if err != nil {
				t.Fatalf("Finish() = %v", err)
			}
			if got != tt.want {
				t.Errorf("Finish() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestGitHubWithoutAUserIsNotASignIn(t *testing.T) {
	t.Parallel()
	p := newGitHub(t, map[string]any{"login": "ada"}, nil)

	_, flow := begin(t, p)
	if _, err := p.Finish(t.Context(), flow, url.Values{"state": {flow.State}, "code": {"the-code"}}); !errors.Is(err, ErrSignInFailed) {
		t.Errorf("Finish() with a user that has no ID = %v, want ErrSignInFailed", err)
	}
	if _, err := p.Finish(t.Context(), flow, url.Values{"state": {flow.State}, "code": {"another-code"}}); !errors.Is(err, ErrSignInFailed) {
		t.Errorf("Finish() with a code GitHub refuses = %v, want ErrSignInFailed", err)
	}
}
