package bootstrap

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/auth"

	"github.com/imlargo/medusa/app/internal/config"
)

const testIssuer = "medusa-test"

// privateKeyPEM returns a new Ed25519 private key the way JWT_PRIVATE_KEYS
// holds it.
func privateKeyPEM(t *testing.T) string {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatalf("encode the key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// Another service verifies the API's access tokens with the keys the API
// publishes, and holds nothing that could sign one.
func TestAnotherServiceVerifiesTheAccessTokensWithThePublishedKeys(t *testing.T) {
	t.Parallel()
	tokens, err := newJWT(config.AuthConfig{JwtPrivateKeys: privateKeyPEM(t), JwtIssuer: testIssuer})
	if err != nil {
		t.Fatalf("newJWT() = %v", err)
	}
	api := httptest.NewServer(newRouter(newTestContainer(t, func(c *Container) { c.JWT = tokens })))
	t.Cleanup(api.Close)

	token, err := tokens.Sign(42, time.Now().Add(time.Minute), auth.WithScopes("orders:read"))
	if err != nil {
		t.Fatalf("Sign() = %v", err)
	}

	verifier, err := auth.NewVerifier[int64](api.URL+jwksPath, testIssuer)
	if err != nil {
		t.Fatalf("NewVerifier() = %v", err)
	}
	claims, err := verifier.Parse(t.Context(), token)
	if err != nil {
		t.Fatalf("the other service refuses the token: %v", err)
	}
	if claims.Subject != 42 || len(claims.Scopes) != 1 {
		t.Errorf("claims = %+v, want the user 42 and its scope", claims)
	}

	// A token for another issuer signed by nobody it knows is refused.
	forged, err := auth.MustNewJWT[int64](strings.Repeat("s", 32), auth.WithIssuer(testIssuer)).Sign(42, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Parse(t.Context(), forged); err == nil {
		t.Error("the other service accepts a token signed with a secret, want it refused")
	}
}

// The move from JWT_SECRET to JWT_PRIVATE_KEYS, and from one key to the
// next, as the configuration expresses them.
func TestTheConfiguredKeysDecideWhoSignsAndWhoIsAccepted(t *testing.T) {
	t.Parallel()
	secret := strings.Repeat("s", 32)
	first, second := privateKeyPEM(t), privateKeyPEM(t)
	expiresAt := time.Now().Add(time.Minute)

	build := func(t *testing.T, cfg config.AuthConfig) *auth.JWT[int64] {
		t.Helper()
		cfg.JwtIssuer = testIssuer
		tokens, err := newJWT(cfg)
		if err != nil {
			t.Fatalf("newJWT() = %v", err)
		}
		return tokens
	}
	sign := func(t *testing.T, tokens *auth.JWT[int64]) string {
		t.Helper()
		token, err := tokens.Sign(42, expiresAt)
		if err != nil {
			t.Fatalf("Sign() = %v", err)
		}
		return token
	}

	onlySecret := build(t, config.AuthConfig{JwtSecret: secret})
	keyAndSecret := build(t, config.AuthConfig{JwtPrivateKeys: first, JwtSecret: secret})
	onlyKey := build(t, config.AuthConfig{JwtPrivateKeys: first})
	rotated := build(t, config.AuthConfig{JwtPrivateKeys: second + first})

	fromSecret, fromFirst, fromSecond := sign(t, onlySecret), sign(t, keyAndSecret), sign(t, rotated)

	tests := []struct {
		name   string
		tokens *auth.JWT[int64]
		token  string
		accept bool
	}{
		{"with a key and the secret, a token of the secret", keyAndSecret, fromSecret, true},
		{"with a key and the secret, a token of the key", keyAndSecret, fromFirst, true},
		{"with the secret alone, a token of the key", onlySecret, fromFirst, false},
		{"once the secret is removed, a token of the secret", onlyKey, fromSecret, false},
		{"once the secret is removed, a token of the key", onlyKey, fromFirst, true},
		{"after the rotation, a token of the previous key", rotated, fromFirst, true},
		{"after the rotation, a token of the new key", rotated, fromSecond, true},
		{"before the rotation, a token of the new key", onlyKey, fromSecond, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := tt.tokens.Parse(tt.token)
			if accepted := err == nil; accepted != tt.accept {
				t.Errorf("Parse() = %v, want accepted = %t", err, tt.accept)
			}
		})
	}

	if _, err := newJWT(config.AuthConfig{JwtPrivateKeys: "not a key"}); err == nil || !strings.Contains(err.Error(), "JWT_PRIVATE_KEYS") {
		t.Errorf("newJWT() with a value that is not PEM = %v, want an error that names JWT_PRIVATE_KEYS", err)
	}
}

// The limiter's key comes from what every replica shares. It does not
// change when private keys are added next to the secret, so the move to key
// pairs does not split the counters between old and new replicas.
func TestTheSharedSecretIsStableWhileTheSecretStays(t *testing.T) {
	t.Parallel()
	secret, keys := strings.Repeat("s", 32), "pem"
	if got := sharedSecret(config.AuthConfig{JwtSecret: secret, JwtPrivateKeys: keys}); got != secret {
		t.Errorf("sharedSecret() with both = %q, want the secret", got)
	}
	if got := sharedSecret(config.AuthConfig{JwtPrivateKeys: keys}); got != keys {
		t.Errorf("sharedSecret() with keys alone = %q, want the keys", got)
	}
}
