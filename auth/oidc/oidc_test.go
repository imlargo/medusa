package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
)

const (
	clientID    = "the-client"
	redirectURL = "https://api.example.com/callback"
)

// issuer is an OpenID Connect provider for tests: discovery, keys, and a
// token endpoint that checks PKCE and signs an ID token.
type issuer struct {
	t      *testing.T
	server *httptest.Server
	key    *ecdsa.PrivateKey

	mu sync.Mutex
	// grants are the codes handed out, with what the browser sent to get
	// each.
	grants map[string]grant
	// claims are added to the next ID token, over the defaults.
	claims map[string]any
	// signWith replaces the key the next ID token is signed with.
	signWith *ecdsa.PrivateKey
	// exchanges counts the calls to the token endpoint.
	exchanges int
}

type grant struct {
	nonce     string
	challenge string
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	iss := &issuer{t: t, key: key, grants: map[string]grant{}, claims: map[string]any{}}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                iss.server.URL,
			"authorization_endpoint":                iss.server.URL + "/authorize",
			"token_endpoint":                        iss.server.URL + "/token",
			"jwks_uri":                              iss.server.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"ES256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &iss.key.PublicKey, KeyID: "test", Algorithm: "ES256", Use: "sig"},
		}})
	})
	mux.HandleFunc("/token", iss.token)

	iss.server = httptest.NewServer(mux)
	t.Cleanup(iss.server.Close)
	return iss
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// token is the token endpoint: it trades a code for an ID token, only with
// the PKCE verifier of the challenge the code was handed out for.
func (iss *issuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}

	iss.mu.Lock()
	iss.exchanges++
	granted, known := iss.grants[r.PostForm.Get("code")]
	delete(iss.grants, r.PostForm.Get("code"))
	claims, signWith := iss.claims, iss.signWith
	iss.mu.Unlock()

	challenge := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !known || base64.RawURLEncoding.EncodeToString(challenge[:]) != granted.challenge {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}

	payload := map[string]any{
		"iss":            iss.server.URL,
		"aud":            clientID,
		"sub":            "user-1",
		"exp":            time.Now().Add(time.Minute).Unix(),
		"iat":            time.Now().Unix(),
		"nonce":          granted.nonce,
		"email":          "ada@example.com",
		"email_verified": true,
		"name":           "Ada Lovelace",
	}
	for name, value := range claims {
		payload[name] = value
	}
	key := iss.key
	if signWith != nil {
		key = signWith
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": "an-access-token",
		"token_type":   "Bearer",
		"expires_in":   60,
		"id_token":     iss.sign(key, payload),
	})
}

func (iss *issuer) sign(key *ecdsa.PrivateKey, payload map[string]any) string {
	iss.t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: key, KeyID: "test"}}, nil)
	if err != nil {
		iss.t.Fatal(err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		iss.t.Fatal(err)
	}
	signed, err := signer.Sign(body)
	if err != nil {
		iss.t.Fatal(err)
	}
	token, err := signed.CompactSerialize()
	if err != nil {
		iss.t.Fatal(err)
	}
	return token
}

// set changes a claim of the ID tokens issued from now on.
func (iss *issuer) set(name string, value any) {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	iss.claims[name] = value
}

// signBy makes the ID tokens issued from now on carry the signature of
// another key than the published one.
func (iss *issuer) signBy(key *ecdsa.PrivateKey) {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	iss.signWith = key
}

// authorize is the user signing in at the provider: it reads the URL the
// browser was sent to, as the provider would, and returns the query the
// browser comes back with.
func (iss *issuer) authorize(redirect string) url.Values {
	iss.t.Helper()
	sent, err := url.Parse(redirect)
	if err != nil {
		iss.t.Fatalf("the redirect %q is not a URL: %v", redirect, err)
	}
	query := sent.Query()
	if !strings.HasPrefix(redirect, iss.server.URL+"/authorize?") {
		iss.t.Fatalf("the browser is sent to %q, want the provider's authorization endpoint", redirect)
	}
	for name, want := range map[string]string{
		"response_type":         "code",
		"client_id":             clientID,
		"redirect_uri":          redirectURL,
		"code_challenge_method": "S256",
	} {
		if got := query.Get(name); got != want {
			iss.t.Fatalf("the redirect has %s=%q, want %q", name, got, want)
		}
	}
	if query.Get("state") == "" || query.Get("code_challenge") == "" || query.Get("nonce") == "" {
		iss.t.Fatalf("the redirect %q lacks a state, a PKCE challenge or a nonce", redirect)
	}
	if scopes := strings.Fields(query.Get("scope")); !slices.Contains(scopes, "openid") || !slices.Contains(scopes, "email") {
		iss.t.Fatalf("the redirect asks for %q, want openid and email", scopes)
	}

	code := rand.Text()
	iss.mu.Lock()
	iss.grants[code] = grant{nonce: query.Get("nonce"), challenge: query.Get("code_challenge")}
	iss.mu.Unlock()
	return url.Values{"state": {query.Get("state")}, "code": {code}}
}

func (iss *issuer) provider(opts ...Option) *Provider {
	iss.t.Helper()
	p, err := New(iss.t.Context(), "example", iss.server.URL, Config{ClientID: clientID, ClientSecret: "the-secret", RedirectURL: redirectURL}, opts...)
	if err != nil {
		iss.t.Fatalf("New() = %v", err)
	}
	return p
}

func TestASignInReturnsWhoTheProviderSaysSignedIn(t *testing.T) {
	t.Parallel()
	iss := newIssuer(t)
	p := iss.provider()

	redirect, flow := p.Begin()
	if flow.State == "" || flow.Nonce == "" || flow.Verifier == "" {
		t.Fatalf("Begin() flow = %+v, want a state, a nonce and a verifier", flow)
	}
	if strings.Contains(redirect, flow.Verifier) {
		t.Error("the redirect carries the PKCE verifier, want only its hash")
	}

	got, err := p.Finish(t.Context(), flow, iss.authorize(redirect))
	if err != nil {
		t.Fatalf("Finish() = %v", err)
	}
	want := Identity{Provider: "example", Subject: "user-1", Email: "ada@example.com", EmailVerified: true, Name: "Ada Lovelace"}
	if got != want {
		t.Errorf("Finish() = %+v, want %+v", got, want)
	}

	_, other := p.Begin()
	if other.State == flow.State || other.Nonce == flow.Nonce || other.Verifier == flow.Verifier {
		t.Error("two sign-ins share a state, a nonce or a verifier, want each its own")
	}
}

// A flow is stored between two requests: it has to survive that.
func TestAFlowSurvivesBeingStored(t *testing.T) {
	t.Parallel()
	iss := newIssuer(t)
	p := iss.provider()

	redirect, flow := p.Begin()
	stored, err := json.Marshal(flow)
	if err != nil {
		t.Fatal(err)
	}
	var loaded Flow
	if err := json.Unmarshal(stored, &loaded); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Finish(t.Context(), loaded, iss.authorize(redirect)); err != nil {
		t.Errorf("Finish() with a flow that was stored and loaded = %v", err)
	}
}

func TestFinishRefusesACallbackThatIsNotTheFlows(t *testing.T) {
	t.Parallel()
	iss := newIssuer(t)
	p := iss.provider()

	redirect, flow := p.Begin()
	callback := iss.authorize(redirect)
	_, another := p.Begin()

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
		{"the user declined", flow, url.Values{"state": callback["state"], "error": {"access_denied"}}, ErrSignInRefused},
		// Without the state, an error in the query proves nothing: anyone
		// can send it.
		{"an error with no state", flow, url.Values{"error": {"access_denied"}}, ErrInvalidCallback},
	}
	for _, tt := range tests {
		if _, err := p.Finish(t.Context(), tt.flow, tt.callback); !errors.Is(err, tt.want) {
			t.Errorf("%s: Finish() = %v, want %v", tt.name, err, tt.want)
		}
	}
	iss.mu.Lock()
	defer iss.mu.Unlock()
	if iss.exchanges != 0 {
		t.Errorf("the provider was called %d times for callbacks that were refused, want none", iss.exchanges)
	}
}

// The code is worth nothing without the verifier of the flow that asked
// for it: someone who intercepts the callback cannot finish the sign-in.
func TestACodeIsOnlyExchangedWithItsVerifier(t *testing.T) {
	t.Parallel()
	iss := newIssuer(t)
	p := iss.provider()

	redirect, flow := p.Begin()
	callback := iss.authorize(redirect)

	stolen := flow
	stolen.Verifier = "a-verifier-the-thief-made-up-0123456789abcdef"
	if _, err := p.Finish(t.Context(), stolen, callback); !errors.Is(err, ErrSignInFailed) {
		t.Errorf("Finish() with another verifier = %v, want ErrSignInFailed", err)
	}
}

func TestFinishRefusesAnIDTokenThatDoesNotVerify(t *testing.T) {
	t.Parallel()
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		tamper func(iss *issuer)
	}{
		{"for another sign-in", func(iss *issuer) { iss.set("nonce", "the-nonce-of-another-sign-in") }},
		{"for another application", func(iss *issuer) { iss.set("aud", "another-client") }},
		{"from another issuer", func(iss *issuer) { iss.set("iss", "https://evil.example.com") }},
		{"expired", func(iss *issuer) { iss.set("exp", time.Now().Add(-time.Hour).Unix()) }},
		{"signed with another key", func(iss *issuer) { iss.signBy(otherKey) }},
		{"without a subject", func(iss *issuer) { iss.set("sub", "") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := newIssuer(t)
			p := iss.provider()
			tt.tamper(iss)

			redirect, flow := p.Begin()
			if got, err := p.Finish(t.Context(), flow, iss.authorize(redirect)); !errors.Is(err, ErrSignInFailed) {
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
			iss := newIssuer(t)
			p := iss.provider()
			iss.set("email_verified", tt.claim)

			redirect, flow := p.Begin()
			got, err := p.Finish(t.Context(), flow, iss.authorize(redirect))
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
		iss := newIssuer(t)
		p := iss.provider()
		iss.set("email", "")

		redirect, flow := p.Begin()
		got, err := p.Finish(t.Context(), flow, iss.authorize(redirect))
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
		claim    any
		verified bool
	}{
		{"with the domain verified", true, true},
		{"without the claim", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := newIssuer(t)
			verified := func(claims idClaims) bool { return bool(claims.DomainVerified) }
			p, err := discover(t.Context(), NameMicrosoft, iss.server.URL, Config{ClientID: clientID, RedirectURL: redirectURL}, verified, nil)
			if err != nil {
				t.Fatalf("discover() = %v", err)
			}
			// What Entra sends: an email, and email_verified says nothing.
			iss.set("email_verified", true)
			iss.set("xms_edov", tt.claim)

			redirect, flow := p.Begin()
			got, err := p.Finish(t.Context(), flow, iss.authorize(redirect))
			if err != nil || got.Provider != NameMicrosoft || got.EmailVerified != tt.verified {
				t.Errorf("Finish() = %+v, %v, want EmailVerified %v", got, err, tt.verified)
			}
		})
	}

	for _, tenant := range []string{"", "common", "Organizations", "consumers"} {
		if _, err := Microsoft(t.Context(), tenant, Config{ClientID: clientID, RedirectURL: redirectURL}); err == nil {
			t.Errorf("Microsoft(%q) = nil, want it refused: the issuer of a shared endpoint cannot be checked", tenant)
		}
	}
}

func TestAProviderThatDoesNotAnswerIsUnavailable(t *testing.T) {
	t.Parallel()
	iss := newIssuer(t)
	p := iss.provider()

	redirect, flow := p.Begin()
	callback := iss.authorize(redirect)
	iss.server.Close()

	if _, err := p.Finish(t.Context(), flow, callback); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("Finish() with the provider down = %v, want ErrProviderUnavailable", err)
	}
}

func TestNewRefusesWiringMistakes(t *testing.T) {
	t.Parallel()
	iss := newIssuer(t)
	valid := Config{ClientID: clientID, RedirectURL: redirectURL}

	tests := []struct {
		name     string
		provider string
		issuer   string
		cfg      Config
		opts     []Option
	}{
		{"no name", "", iss.server.URL, valid, nil},
		{"no client ID", "example", iss.server.URL, Config{RedirectURL: redirectURL}, nil},
		{"no redirect URL", "example", iss.server.URL, Config{ClientID: clientID}, nil},
		{"a relative redirect URL", "example", iss.server.URL, Config{ClientID: clientID, RedirectURL: "/callback"}, nil},
		{"a nil HTTP client", "example", iss.server.URL, valid, []Option{WithHTTPClient(nil)}},
		// The configuration names another issuer than the one asked.
		{"an issuer that is another one", "example", iss.server.URL + "/other", valid, nil},
	}
	for _, tt := range tests {
		if _, err := New(t.Context(), tt.provider, tt.issuer, tt.cfg, tt.opts...); err == nil {
			t.Errorf("%s: New() = nil, want an error", tt.name)
		}
	}
}

func TestScopesTheApplicationAddsAreAskedForOnce(t *testing.T) {
	t.Parallel()
	iss := newIssuer(t)
	p, err := New(t.Context(), "example", iss.server.URL, Config{ClientID: clientID, RedirectURL: redirectURL, Scopes: []string{"email", "groups", ""}})
	if err != nil {
		t.Fatalf("New() = %v", err)
	}

	redirect, _ := p.Begin()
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

			redirect, flow := p.Begin()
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

	_, flow := p.Begin()
	if _, err := p.Finish(t.Context(), flow, url.Values{"state": {flow.State}, "code": {"the-code"}}); !errors.Is(err, ErrSignInFailed) {
		t.Errorf("Finish() with a user that has no ID = %v, want ErrSignInFailed", err)
	}
	if _, err := p.Finish(t.Context(), flow, url.Values{"state": {flow.State}, "code": {"another-code"}}); !errors.Is(err, ErrSignInFailed) {
		t.Errorf("Finish() with a code GitHub refuses = %v, want ErrSignInFailed", err)
	}
}
