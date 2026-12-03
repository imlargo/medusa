package auth_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/imlargo/medusa/auth"
)

const testIssuer = "https://id.example.test/"

// keyServer is an issuer's key set endpoint: it serves whatever handler it
// holds now and counts the requests.
type keyServer struct {
	*httptest.Server
	hits    atomic.Int64
	mu      sync.Mutex
	handler http.Handler
}

func newKeyServer(t *testing.T, handler http.Handler) *keyServer {
	t.Helper()
	s := &keyServer{handler: handler}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.mu.Lock()
		current := s.handler
		s.mu.Unlock()
		current.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *keyServer) serve(handler http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = handler
}

// issuer builds the service that signs: its tokens and its key set.
func issuer(t *testing.T, keys ...auth.SigningKey) *auth.JWT[string] {
	t.Helper()
	tokens, err := auth.NewJWTWithKeys[string](keys, auth.WithIssuer(testIssuer))
	if err != nil {
		t.Fatalf("NewJWTWithKeys() = %v", err)
	}
	return tokens
}

func signed(t *testing.T, tokens *auth.JWT[string], opts ...auth.SignOption) string {
	t.Helper()
	token, err := tokens.Sign("user-1", time.Now().Add(time.Hour), opts...)
	if err != nil {
		t.Fatalf("Sign() = %v", err)
	}
	return token
}

// One service signs and publishes its keys; another verifies with them and
// never holds a key that signs.
func TestAVerifierAcceptsTheTokensOfTheIssuerItFetchesKeysFrom(t *testing.T) {
	t.Parallel()
	signer := issuer(t, auth.Ed25519Key(newPrivateKey(t)))
	server := newKeyServer(t, signer.JWKS())

	verifier, err := auth.NewVerifier[string](server.URL, testIssuer)
	if err != nil {
		t.Fatalf("NewVerifier() = %v", err)
	}

	claims, err := verifier.Parse(t.Context(), signed(t, signer, auth.WithScopes("orders:read"), auth.WithTenant("acme")))
	if err != nil {
		t.Fatalf("Parse() = %v", err)
	}
	if claims.Subject != "user-1" || claims.Tenant != "acme" || len(claims.Scopes) != 1 {
		t.Errorf("claims = %+v, want the subject, the tenant and the scope of the token", claims)
	}

	// The key set is fetched once, not per token.
	for range 5 {
		if _, err := verifier.Parse(t.Context(), signed(t, signer)); err != nil {
			t.Fatalf("Parse() = %v", err)
		}
	}
	if got := server.hits.Load(); got != 1 {
		t.Errorf("the key set was fetched %d times, want once", got)
	}

	// As an Authenticator it gives the same principal a JWT gives.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+signed(t, signer, auth.WithScopes("orders:read")))
	principal, err := verifier.Authenticate(req)
	if err != nil {
		t.Fatalf("Authenticate() = %v", err)
	}
	if principal.Kind != auth.KindUser || principal.Subject != "user-1" || principal.Method != auth.MethodJWT || !principal.Has("orders:read") {
		t.Errorf("principal = %+v, want the user of the token", principal)
	}
	if _, err := verifier.Authenticate(httptest.NewRequest(http.MethodGet, "/", nil)); !errors.Is(err, auth.ErrNoCredentials) {
		t.Errorf("Authenticate() without a header = %v, want ErrNoCredentials", err)
	}
}

func TestAVerifierRefusesWhatTheIssuerDidNotSignForIt(t *testing.T) {
	t.Parallel()
	private := newPrivateKey(t)
	key := auth.Ed25519Key(private)
	signer := issuer(t, key)
	server := newKeyServer(t, signer.JWKS())

	verifier, err := auth.NewVerifier[string](server.URL, testIssuer, auth.WithAudience("orders-api"))
	if err != nil {
		t.Fatalf("NewVerifier() = %v", err)
	}

	type claims struct {
		jwt.RegisteredClaims
	}
	valid := func() claims {
		return claims{jwt.RegisteredClaims{
			Subject:   "user-1",
			Issuer:    testIssuer,
			Audience:  jwt.ClaimStrings{"orders-api"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		}}
	}
	sign := func(t *testing.T, method jwt.SigningMethod, signingKey any, kid string, c claims) string {
		t.Helper()
		token := jwt.NewWithClaims(method, c)
		if kid != "" {
			token.Header["kid"] = kid
		}
		out, err := token.SignedString(signingKey)
		if err != nil {
			t.Fatalf("sign the test token: %v", err)
		}
		return out
	}
	public, _ := private.Public().(ed25519.PublicKey)
	stranger := newPrivateKey(t)

	if _, err := verifier.Parse(t.Context(), sign(t, jwt.SigningMethodEdDSA, private, key.ID(), valid())); err != nil {
		t.Fatalf("Parse() of a valid token = %v, want it accepted", err)
	}

	tests := map[string]func(t *testing.T) string{
		"empty": func(*testing.T) string { return "" },
		"unsigned": func(t *testing.T) string {
			return sign(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, key.ID(), valid())
		},
		"the public key used as an HMAC secret": func(t *testing.T) string {
			return sign(t, jwt.SigningMethodHS256, []byte(public), key.ID(), valid())
		},
		"no key ID": func(t *testing.T) string {
			return sign(t, jwt.SigningMethodEdDSA, private, "", valid())
		},
		"a stranger's key under a known ID": func(t *testing.T) string {
			return sign(t, jwt.SigningMethodEdDSA, stranger, key.ID(), valid())
		},
		"another issuer": func(t *testing.T) string {
			c := valid()
			c.Issuer = "https://evil.example.test/"
			return sign(t, jwt.SigningMethodEdDSA, private, key.ID(), c)
		},
		"another audience": func(t *testing.T) string {
			c := valid()
			c.Audience = jwt.ClaimStrings{"billing-api"}
			return sign(t, jwt.SigningMethodEdDSA, private, key.ID(), c)
		},
		"no audience": func(t *testing.T) string {
			c := valid()
			c.Audience = nil
			return sign(t, jwt.SigningMethodEdDSA, private, key.ID(), c)
		},
		"expired": func(t *testing.T) string {
			c := valid()
			c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute))
			return sign(t, jwt.SigningMethodEdDSA, private, key.ID(), c)
		},
		"no expiry": func(t *testing.T) string {
			c := valid()
			c.ExpiresAt = nil
			return sign(t, jwt.SigningMethodEdDSA, private, key.ID(), c)
		},
		"no subject": func(t *testing.T) string {
			c := valid()
			c.Subject = ""
			return sign(t, jwt.SigningMethodEdDSA, private, key.ID(), c)
		},
	}
	for name, token := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := verifier.Parse(t.Context(), token(t))
			if err == nil {
				t.Fatalf("Parse() = %+v, want an error", got)
			}
			if errors.Is(err, auth.ErrKeySetUnavailable) {
				t.Errorf("Parse() = %v, want the token refused, not the key set blamed", err)
			}
		})
	}
}

// Identity providers sign with RSA or ECDSA. A verifier accepts the
// algorithm it was told and no other, and reads the key the way that
// algorithm needs it.
func TestAVerifierReadsTheKeysOfOtherAlgorithms(t *testing.T) {
	t.Parallel()
	b64 := base64.RawURLEncoding.EncodeToString

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, err := ecKey.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	rsaJWK := func(kid string, key *rsa.PrivateKey) map[string]string {
		return map[string]string{
			"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}
	}

	server := newKeyServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{
			{"kty": "EC", "crv": "P-256", "kid": "ec", "x": b64(point[1:33]), "y": b64(point[33:])},
			rsaJWK("rsa", rsaKey),
			rsaJWK("weak", weakKey),
			// A key for encryption is not one a signature is checked with.
			{"kty": "RSA", "kid": "enc", "use": "enc", "n": b64(rsaKey.N.Bytes()), "e": b64(big.NewInt(int64(rsaKey.E)).Bytes())},
		}})
	}))

	sign := func(t *testing.T, method jwt.SigningMethod, key any, kid string) string {
		t.Helper()
		token := jwt.NewWithClaims(method, jwt.RegisteredClaims{Subject: "user-1", Issuer: testIssuer, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))})
		token.Header["kid"] = kid
		out, err := token.SignedString(key)
		if err != nil {
			t.Fatalf("sign the test token: %v", err)
		}
		return out
	}

	both, err := auth.NewVerifier[string](server.URL, testIssuer, auth.WithAlgorithms(auth.ES256, auth.RS256))
	if err != nil {
		t.Fatalf("NewVerifier() = %v", err)
	}
	for name, token := range map[string]string{
		"ES256": sign(t, jwt.SigningMethodES256, ecKey, "ec"),
		"RS256": sign(t, jwt.SigningMethodRS256, rsaKey, "rsa"),
	} {
		if _, err := both.Parse(t.Context(), token); err != nil {
			t.Errorf("Parse() of an %s token = %v, want it accepted", name, err)
		}
	}
	for name, token := range map[string]string{
		"an RSA key under 2048 bits":           sign(t, jwt.SigningMethodRS256, weakKey, "weak"),
		"a key that is not for signatures":     sign(t, jwt.SigningMethodRS256, rsaKey, "enc"),
		"a key of another type than the token": sign(t, jwt.SigningMethodRS256, rsaKey, "ec"),
		"an algorithm the key is not for":      sign(t, jwt.SigningMethodES256, ecKey, "rsa"),
		"an algorithm that was not allowed":    sign(t, jwt.SigningMethodRS512, rsaKey, "rsa"),
	} {
		if got, err := both.Parse(t.Context(), token); err == nil {
			t.Errorf("Parse() of a token signed with %s = %+v, want an error", name, got)
		}
	}

	// The default is EdDSA alone: the same valid tokens are refused.
	onlyEdDSA, err := auth.NewVerifier[string](server.URL, testIssuer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := onlyEdDSA.Parse(t.Context(), sign(t, jwt.SigningMethodRS256, rsaKey, "rsa")); err == nil {
		t.Error("Parse() of an RS256 token by a verifier of EdDSA = nil, want an error")
	}
}

// While no key set could be fetched the verifier cannot tell a valid token
// from a forged one, and says that instead of blaming the token.
func TestAVerifierWithoutAKeySetSaysSo(t *testing.T) {
	t.Parallel()
	signer := issuer(t, auth.Ed25519Key(newPrivateKey(t)))
	token := signed(t, signer)

	down := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	tests := map[string]http.Handler{
		"the issuer is down": down,
		"the answer is not a key set": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>maintenance</html>"))
		}),
	}
	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := newKeyServer(t, handler)
			verifier, err := auth.NewVerifier[string](server.URL, testIssuer, auth.WithKeySetRefetchInterval(time.Nanosecond))
			if err != nil {
				t.Fatal(err)
			}

			if _, err := verifier.Parse(t.Context(), token); !errors.Is(err, auth.ErrKeySetUnavailable) {
				t.Fatalf("Parse() = %v, want ErrKeySetUnavailable", err)
			}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			if _, err := verifier.Authenticate(req); !errors.Is(err, auth.ErrKeySetUnavailable) || errors.Is(err, auth.ErrInvalidToken) {
				t.Errorf("Authenticate() = %v, want ErrKeySetUnavailable and not an invalid token", err)
			}

			// The issuer comes back, and so do the tokens.
			server.serve(signer.JWKS())
			if _, err := verifier.Parse(t.Context(), token); err != nil {
				t.Errorf("Parse() once the issuer is back = %v, want the token accepted", err)
			}
		})
	}
}

// Requests that arrive while the key set is on its way wait for it: they
// neither fetch it again nor fail.
func TestRequestsShareOneFetchOfTheKeySet(t *testing.T) {
	t.Parallel()
	signer := issuer(t, auth.Ed25519Key(newPrivateKey(t)))
	release := make(chan struct{})
	server := newKeyServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		signer.JWKS().ServeHTTP(w, r)
	}))
	verifier, err := auth.NewVerifier[string](server.URL, testIssuer)
	if err != nil {
		t.Fatal(err)
	}

	const callers = 20
	token := signed(t, signer)
	errs := make(chan error, callers)
	for range callers {
		go func() {
			_, err := verifier.Parse(t.Context(), token)
			errs <- err
		}()
	}
	close(release)
	for range callers {
		if err := <-errs; err != nil {
			t.Errorf("Parse() = %v, want every caller served by the one fetch", err)
		}
	}
	if got := server.hits.Load(); got != 1 {
		t.Errorf("the key set was fetched %d times, want once", got)
	}
}

// A caller that gives up stops waiting for the key set.
func TestParseStopsWaitingWhenItsContextEnds(t *testing.T) {
	t.Parallel()
	signer := issuer(t, auth.Ed25519Key(newPrivateKey(t)))
	block := make(chan struct{})
	server := newKeyServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	t.Cleanup(func() { close(block) })

	verifier, err := auth.NewVerifier[string](server.URL, testIssuer)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := verifier.Parse(ctx, signed(t, signer)); !errors.Is(err, auth.ErrKeySetUnavailable) {
		t.Errorf("Parse() with a context that ended = %v, want ErrKeySetUnavailable", err)
	}
}

func TestNewVerifierRefusesWhatItCannotUse(t *testing.T) {
	t.Parallel()
	const keys = "https://id.example.test/.well-known/jwks.json"

	tests := map[string]func() error{
		"no URL": func() error { _, err := auth.NewVerifier[string]("", testIssuer); return err },
		"a URL that is not http": func() error {
			_, err := auth.NewVerifier[string]("file:///etc/keys.json", testIssuer)
			return err
		},
		"no issuer": func() error { _, err := auth.NewVerifier[string](keys, ""); return err },
		"HS256": func() error {
			_, err := auth.NewVerifier[string](keys, testIssuer, auth.WithAlgorithms("HS256"))
			return err
		},
		"none": func() error {
			_, err := auth.NewVerifier[string](keys, testIssuer, auth.WithAlgorithms("none"))
			return err
		},
		"no algorithm": func() error {
			_, err := auth.NewVerifier[string](keys, testIssuer, auth.WithAlgorithms())
			return err
		},
		"a TTL of zero": func() error {
			_, err := auth.NewVerifier[string](keys, testIssuer, auth.WithKeySetTTL(0))
			return err
		},
	}
	for name, build := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := build(); err == nil {
				t.Error("NewVerifier() = nil error, want one")
			}
		})
	}
}
