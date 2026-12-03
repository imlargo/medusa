// Package oidctest is an OpenID Connect provider for tests: discovery, keys
// and a token endpoint that checks PKCE and signs ID tokens, on a local
// server. A test builds a provider on it and plays the user:
//
//	issuer := oidctest.New(t)
//	provider, err := oidc.New("example", issuer.URL(), oidc.Config{ClientID: "app", RedirectURL: callbackURL})
//
//	redirect, flow, err := provider.Begin(ctx)
//	callback := issuer.SignIn(redirect, oidctest.User{Subject: "u1", Email: "ada@example.com", EmailVerified: true})
//	identity, err := provider.Finish(ctx, flow, callback)
//
// It checks what a real provider checks of the request it is sent: a code
// is exchanged once, with the PKCE verifier of its challenge and the
// redirect URL it was asked with.
package oidctest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// keyID names the key the issuer publishes.
const keyID = "oidctest"

// User is who signs in at the issuer.
type User struct {
	// Subject identifies the user. Empty means "user-1".
	Subject string

	Email         string
	EmailVerified bool
	Name          string

	// Claims are added to the ID token, over the ones above and over the
	// ones the issuer sets ("iss", "aud", "exp", "nonce"): a test that
	// needs a token that should not verify sets them here.
	Claims map[string]any
}

// Issuer is the provider. It is safe for concurrent use.
type Issuer struct {
	t      testing.TB
	server *httptest.Server
	key    *ecdsa.PrivateKey

	mu        sync.Mutex
	grants    map[string]grant
	forged    *ecdsa.PrivateKey
	exchanges int
}

// grant is a code that was handed out, with the request it answers.
type grant struct {
	clientID    string
	redirectURI string
	nonce       string
	challenge   string
	user        User
}

// New starts an issuer that is closed when the test ends.
func New(t testing.TB) *Issuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("oidctest: generate the signing key: %v", err)
	}
	issuer := &Issuer{t: t, key: key, grants: map[string]grant{}}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                issuer.server.URL,
			"authorization_endpoint":                issuer.server.URL + "/authorize",
			"token_endpoint":                        issuer.server.URL + "/token",
			"jwks_uri":                              issuer.server.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{string(jose.ES256)},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &issuer.key.PublicKey, KeyID: keyID, Algorithm: string(jose.ES256), Use: "sig"},
		}})
	})
	mux.HandleFunc("/token", issuer.token)

	issuer.server = httptest.NewServer(mux)
	t.Cleanup(issuer.server.Close)
	return issuer
}

// URL is the issuer: what a provider is discovered at.
func (i *Issuer) URL() string { return i.server.URL }

// Close stops the issuer before the test ends, for a test of a provider
// that does not answer.
func (i *Issuer) Close() { i.server.Close() }

// SignIn is user signing in and consenting. redirectURL is where the
// application sent the browser; the result is the query the browser comes
// back to the application with.
//
// It fails the test when redirectURL is not a request this issuer would
// accept: not its authorization endpoint, no state, no S256 PKCE
// challenge, no nonce, or without the "openid" scope.
func (i *Issuer) SignIn(redirectURL string, user User) url.Values {
	i.t.Helper()
	query := i.request(redirectURL)

	code := rand.Text()
	i.mu.Lock()
	i.grants[code] = grant{
		clientID:    query.Get("client_id"),
		redirectURI: query.Get("redirect_uri"),
		nonce:       query.Get("nonce"),
		challenge:   query.Get("code_challenge"),
		user:        user,
	}
	i.mu.Unlock()
	return url.Values{"state": {query.Get("state")}, "code": {code}}
}

// Decline is the user refusing at the issuer: the browser comes back with
// an error and no code.
func (i *Issuer) Decline(redirectURL string) url.Values {
	i.t.Helper()
	query := i.request(redirectURL)
	return url.Values{"state": {query.Get("state")}, "error": {"access_denied"}}
}

// request reads redirectURL the way the issuer's authorization endpoint
// would.
func (i *Issuer) request(redirectURL string) url.Values {
	i.t.Helper()
	sent, err := url.Parse(redirectURL)
	if err != nil {
		i.t.Fatalf("oidctest: the redirect %q is not a URL: %v", redirectURL, err)
	}
	if !strings.HasPrefix(redirectURL, i.server.URL+"/authorize?") {
		i.t.Fatalf("oidctest: the browser is sent to %q, want this issuer's authorization endpoint", redirectURL)
	}

	query := sent.Query()
	for _, name := range []string{"client_id", "redirect_uri", "state", "nonce", "code_challenge"} {
		if query.Get(name) == "" {
			i.t.Fatalf("oidctest: the redirect %q has no %s", redirectURL, name)
		}
	}
	if got := query.Get("response_type"); got != "code" {
		i.t.Fatalf("oidctest: the redirect asks for response_type %q, want code", got)
	}
	if got := query.Get("code_challenge_method"); got != "S256" {
		i.t.Fatalf("oidctest: the redirect has the PKCE method %q, want S256", got)
	}
	if !slices.Contains(strings.Fields(query.Get("scope")), "openid") {
		i.t.Fatalf("oidctest: the redirect asks for the scopes %q, want openid among them", query.Get("scope"))
	}
	return query
}

// ForgeSignatures makes the ID tokens issued from now on carry the
// signature of a key the issuer does not publish, as a token made by
// someone else would.
func (i *Issuer) ForgeSignatures() {
	i.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		i.t.Fatalf("oidctest: generate a key: %v", err)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.forged = key
}

// Exchanges returns how many times the token endpoint was called.
func (i *Issuer) Exchanges() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.exchanges
}

// token trades a code for an ID token: once, with the PKCE verifier of the
// challenge and the redirect URL the code was asked with.
func (i *Issuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}

	i.mu.Lock()
	i.exchanges++
	granted, known := i.grants[r.PostForm.Get("code")]
	delete(i.grants, r.PostForm.Get("code"))
	key := i.key
	if i.forged != nil {
		key = i.forged
	}
	i.mu.Unlock()

	challenge := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !known ||
		r.PostForm.Get("grant_type") != "authorization_code" ||
		r.PostForm.Get("redirect_uri") != granted.redirectURI ||
		base64.RawURLEncoding.EncodeToString(challenge[:]) != granted.challenge {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}

	subject := granted.user.Subject
	if subject == "" {
		subject = "user-1"
	}
	claims := map[string]any{
		"iss":            i.server.URL,
		"aud":            granted.clientID,
		"sub":            subject,
		"exp":            time.Now().Add(time.Minute).Unix(),
		"iat":            time.Now().Unix(),
		"nonce":          granted.nonce,
		"email":          granted.user.Email,
		"email_verified": granted.user.EmailVerified,
		"name":           granted.user.Name,
	}
	maps.Copy(claims, granted.user.Claims)

	idToken, err := sign(key, claims)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": "an-access-token",
		"token_type":   "Bearer",
		"expires_in":   60,
		"id_token":     idToken,
	})
}

func sign(key *ecdsa.PrivateKey, claims map[string]any) (string, error) {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: key, KeyID: keyID}}, nil)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signed, err := signer.Sign(body)
	if err != nil {
		return "", err
	}
	return signed.CompactSerialize()
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
