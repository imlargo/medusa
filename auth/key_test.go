package auth_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/imlargo/medusa/auth"
)

// newPrivateKey returns a fresh Ed25519 private key.
func newPrivateKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	return private
}

// pemOf writes a private key the way openssl genpkey prints it.
func pemOf(t *testing.T, private any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatalf("encode the key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// header returns the header of a token, unverified.
func header(t *testing.T, token string) map[string]any {
	t.Helper()
	parsed, _, err := jwt.NewParser().ParseUnverified(token, jwt.MapClaims{})
	if err != nil {
		t.Fatalf("read the token: %v", err)
	}
	return parsed.Header
}

func TestATokenOfAKeyPairIsEdDSAAndNamesItsKey(t *testing.T) {
	t.Parallel()
	key := auth.Ed25519Key(newPrivateKey(t))
	tokens, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{key}, auth.WithIssuer("api"))
	if err != nil {
		t.Fatalf("NewJWTWithKeys() = %v", err)
	}

	token, err := tokens.Sign(42, time.Now().Add(time.Hour), auth.WithScopes("orders:read"))
	if err != nil {
		t.Fatalf("Sign() = %v", err)
	}
	if got := header(t, token); got["alg"] != "EdDSA" || got["kid"] != key.ID() || key.ID() == "" {
		t.Errorf("header = %v, want alg EdDSA and kid %q", got, key.ID())
	}

	claims, err := tokens.Parse(token)
	if err != nil {
		t.Fatalf("Parse() = %v", err)
	}
	if claims.Subject != 42 || len(claims.Scopes) != 1 || claims.Scopes[0] != "orders:read" {
		t.Errorf("claims = %+v, want subject 42 with its scope", claims)
	}
}

// The ID of a key is the RFC 7638 thumbprint of its public key, so every
// process that holds the key gives it the same one. The vector is the one of
// RFC 8037, appendix A.3.
func TestTheKeyIDIsTheThumbprintOfThePublicKey(t *testing.T) {
	t.Parallel()
	seed, err := base64.RawURLEncoding.DecodeString("nWGxne_9WmC6hEr0kuwsxERJxWl7MmkZcDusAxyuf2A")
	if err != nil {
		t.Fatal(err)
	}
	key := auth.Ed25519Key(ed25519.NewKeyFromSeed(seed))
	if want := "kPrK_qmxVWaYVA9wwBF6Iuo3vVzz7TxHCTwXBygrS4k"; key.ID() != want {
		t.Errorf("ID() = %q, want %q", key.ID(), want)
	}
	if id := auth.SecretKey(secret).ID(); id != "" {
		t.Errorf("the ID of a secret = %q, want none", id)
	}
}

// Rotation: the first key signs, and the tokens of every key are accepted.
func TestTheFirstKeySignsAndEveryKeyVerifies(t *testing.T) {
	t.Parallel()
	previous, next := auth.Ed25519Key(newPrivateKey(t)), auth.Ed25519Key(newPrivateKey(t))
	expiresAt := time.Now().Add(time.Hour)

	before, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{previous})
	if err != nil {
		t.Fatal(err)
	}
	old, err := before.Sign(1, expiresAt)
	if err != nil {
		t.Fatal(err)
	}

	// Deploy one: the new key is known, and the previous one still signs.
	announced, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{previous, next})
	if err != nil {
		t.Fatal(err)
	}
	// Deploy two: the new key signs.
	rotated, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{next, previous})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := rotated.Sign(1, expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if got := header(t, fresh)["kid"]; got != next.ID() {
		t.Errorf("the new token names the key %v, want the first one, %q", got, next.ID())
	}

	for name, tokens := range map[string]*auth.JWT[int64]{"announced": announced, "rotated": rotated} {
		for which, token := range map[string]string{"old": old, "fresh": fresh} {
			if _, err := tokens.Parse(token); err != nil {
				t.Errorf("%s: Parse() of the %s token = %v, want it accepted", name, which, err)
			}
		}
	}

	// Deploy three: the previous key is gone, and so are its tokens.
	retired, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{next})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := retired.Parse(old); err == nil {
		t.Error("Parse() of a token of a removed key = nil, want an error")
	}
	// A process that never had the new key refuses its tokens.
	if _, err := before.Parse(fresh); err == nil {
		t.Error("Parse() of a token of an unknown key = nil, want an error")
	}
}

// The move from NewJWT: the secret among the keys keeps the HS256 tokens
// valid while the key pair takes over.
func TestASecretAmongTheKeysMovesFromHS256(t *testing.T) {
	t.Parallel()
	key := auth.Ed25519Key(newPrivateKey(t))
	expiresAt := time.Now().Add(time.Hour)

	legacy, err := auth.MustNewJWT[int64](secret).Sign(7, expiresAt)
	if err != nil {
		t.Fatal(err)
	}

	accepting, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{auth.SecretKey(secret), key})
	if err != nil {
		t.Fatal(err)
	}
	stillHS256, err := accepting.Sign(7, expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if got := header(t, stillHS256); got["alg"] != "HS256" || got["kid"] != nil {
		t.Errorf("header = %v, want HS256 and no kid while the secret is first", got)
	}
	// A process that still runs NewJWT accepts it.
	if _, err := auth.MustNewJWT[int64](secret).Parse(stillHS256); err != nil {
		t.Errorf("NewJWT refuses a token of the secret: %v", err)
	}

	signing, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{key, auth.SecretKey(secret)})
	if err != nil {
		t.Fatal(err)
	}
	eddsa, err := signing.Sign(7, expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"legacy": legacy, "EdDSA": eddsa} {
		if _, err := accepting.Parse(token); err != nil {
			t.Errorf("with the secret first, the %s token = %v, want it accepted", name, err)
		}
		if _, err := signing.Parse(token); err != nil {
			t.Errorf("with the key first, the %s token = %v, want it accepted", name, err)
		}
	}

	done, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := done.Parse(legacy); err == nil {
		t.Error("Parse() of an HS256 token once the secret is gone = nil, want an error")
	}
}

// A token is checked with the key its header names, by an algorithm of one
// of the keys, and with nothing else.
func TestATokenCannotChooseHowItIsVerified(t *testing.T) {
	t.Parallel()
	private := newPrivateKey(t)
	key := auth.Ed25519Key(private)
	public, _ := private.Public().(ed25519.PublicKey)
	stranger := newPrivateKey(t)

	onlyKey, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{key}, auth.WithIssuer("api"))
	if err != nil {
		t.Fatal(err)
	}
	withSecret, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{key, auth.SecretKey(secret)}, auth.WithIssuer("api"))
	if err != nil {
		t.Fatal(err)
	}

	sign := func(t *testing.T, method jwt.SigningMethod, signingKey any, kid any) string {
		t.Helper()
		token := jwt.NewWithClaims(method, jwt.RegisteredClaims{Subject: "42", Issuer: "api", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))})
		if kid != nil {
			token.Header["kid"] = kid
		}
		signed, err := token.SignedString(signingKey)
		if err != nil {
			t.Fatalf("sign the test token: %v", err)
		}
		return signed
	}

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tests := map[string]string{
		"unsigned":                               sign(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, key.ID()),
		"the public key used as an HMAC secret":  sign(t, jwt.SigningMethodHS256, []byte(public), key.ID()),
		"the same, with no key ID":               sign(t, jwt.SigningMethodHS256, []byte(public), nil),
		"a key nobody gave":                      sign(t, jwt.SigningMethodEdDSA, stranger, auth.Ed25519Key(stranger).ID()),
		"a stranger's key under a known ID":      sign(t, jwt.SigningMethodEdDSA, stranger, key.ID()),
		"the right key with no key ID":           sign(t, jwt.SigningMethodEdDSA, private, nil),
		"a key ID that is not a string":          sign(t, jwt.SigningMethodEdDSA, private, 7),
		"an algorithm of no key, under known ID": sign(t, jwt.SigningMethodES256, ecKey, key.ID()),
	}
	for name, token := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for which, tokens := range map[string]*auth.JWT[int64]{"keys only": onlyKey, "keys and a secret": withSecret} {
				if claims, err := tokens.Parse(token); err == nil {
					t.Errorf("%s: Parse() = %+v, want an error", which, claims)
				}
			}
		})
	}

	// A token of the secret is the secret's whatever key ID it carries: there
	// is one secret, and the signature decides.
	if _, err := withSecret.Parse(sign(t, jwt.SigningMethodHS256, []byte(secret), key.ID())); err != nil {
		t.Errorf("Parse() of a token of the secret that names a key = %v, want it accepted", err)
	}

	// The control: the same helper makes a token that is accepted.
	if _, err := onlyKey.Parse(sign(t, jwt.SigningMethodEdDSA, private, key.ID())); err != nil {
		t.Errorf("Parse() of a token of the key = %v, want it accepted", err)
	}
}

func TestNewJWTWithKeysRefusesKeysItCannotUse(t *testing.T) {
	t.Parallel()
	key := auth.Ed25519Key(newPrivateKey(t))

	tests := map[string][]auth.SigningKey{
		"no key":             nil,
		"an empty secret":    {auth.SecretKey("")},
		"two secrets":        {auth.SecretKey(secret), auth.SecretKey("another")},
		"the same key twice": {key, key},
		"a truncated key":    {auth.Ed25519Key(ed25519.PrivateKey("short"))},
		"the zero value":     {{}},
	}
	for name, keys := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := auth.NewJWTWithKeys[int64](keys); err == nil {
				t.Error("NewJWTWithKeys() = nil error, want one")
			}
		})
	}
}

func TestParseKeysReadsPEMBlocksInOrder(t *testing.T) {
	t.Parallel()
	first, second := newPrivateKey(t), newPrivateKey(t)

	keys, err := auth.ParseKeys("# the signing key\n" + pemOf(t, first) + "\n# the previous one\n" + pemOf(t, second))
	if err != nil {
		t.Fatalf("ParseKeys() = %v", err)
	}
	if len(keys) != 2 || keys[0].ID() != auth.Ed25519Key(first).ID() || keys[1].ID() != auth.Ed25519Key(second).ID() {
		t.Errorf("ParseKeys() = %d keys, want the two given, in their order", len(keys))
	}
}

func TestParseKeysRefusesWhatIsNotAnEd25519PrivateKey(t *testing.T) {
	t.Parallel()
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	private := newPrivateKey(t)
	publicDER, err := x509.MarshalPKIXPublicKey(private.Public())
	if err != nil {
		t.Fatal(err)
	}

	tests := map[string]string{
		"nothing":               "",
		"no PEM":                "not a key",
		"a public key":          string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})),
		"a key of another kind": pemOf(t, ecKey),
		"a block that is not a key": string(pem.EncodeToMemory(&pem.Block{
			Type: "PRIVATE KEY", Bytes: []byte("not DER"),
		})),
		"a good key followed by a bad one": pemOf(t, private) + string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("x")})),
		// A block cut short is passed over by the PEM decoder: the key
		// after it must not sign in its place.
		"a block cut short before a good key": strings.Replace(pemOf(t, private), "-----END PRIVATE KEY-----\n", "", 1) + pemOf(t, newPrivateKey(t)),
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			keys, err := auth.ParseKeys(input)
			if err == nil {
				t.Fatalf("ParseKeys() = %d keys, want an error", len(keys))
			}
			// The input holds private keys: an error never quotes it.
			if input != "" && strings.Contains(err.Error(), strings.TrimSpace(input)) {
				t.Errorf("the error quotes its input: %v", err)
			}
		})
	}
}

func TestJWKSPublishesThePublicKeysAndNothingElse(t *testing.T) {
	t.Parallel()
	first, second := newPrivateKey(t), newPrivateKey(t)
	tokens, err := auth.NewJWTWithKeys[int64]([]auth.SigningKey{auth.Ed25519Key(first), auth.SecretKey(secret), auth.Ed25519Key(second)})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	tokens.JWKS().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/jwk-set+json" {
		t.Errorf("Content-Type = %q, want application/jwk-set+json", got)
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "max-age=") || !strings.Contains(got, "public") {
		t.Errorf("Cache-Control = %q, want a public max-age", got)
	}

	var set struct {
		Keys []map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &set); err != nil {
		t.Fatalf("the body is not JSON: %v", err)
	}
	if len(set.Keys) != 2 {
		t.Fatalf("the set has %d keys, want the two key pairs and not the secret: %s", len(set.Keys), rec.Body)
	}
	for i, private := range []ed25519.PrivateKey{first, second} {
		public, _ := private.Public().(ed25519.PublicKey)
		want := map[string]string{
			"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig",
			"kid": auth.Ed25519Key(private).ID(),
			"x":   base64.RawURLEncoding.EncodeToString(public),
		}
		if got := set.Keys[i]; len(got) != len(want) {
			t.Errorf("key %d = %v, want exactly %v", i, got, want)
		}
		for member, value := range want {
			if set.Keys[i][member] != value {
				t.Errorf("key %d: %s = %q, want %q", i, member, set.Keys[i][member], value)
			}
		}
	}
	// Nothing of a private key or of the secret is in the answer.
	for _, private := range []ed25519.PrivateKey{first, second} {
		if strings.Contains(rec.Body.String(), base64.RawURLEncoding.EncodeToString(private.Seed())) {
			t.Error("the set holds a private key")
		}
	}

	post := httptest.NewRecorder()
	tokens.JWKS().ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/.well-known/jwks.json", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d, want 405", post.Code)
	}

	// With a secret alone there is nothing to publish.
	empty := httptest.NewRecorder()
	auth.MustNewJWT[int64](secret).JWKS().ServeHTTP(empty, httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil))
	if got := strings.TrimSpace(empty.Body.String()); got != `{"keys":[]}` {
		t.Errorf("the set of a secret = %s, want no keys", got)
	}
}
