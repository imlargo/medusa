package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// rotatingIssuer signs with whatever keys it holds now and serves their key
// set, counting the fetches.
type rotatingIssuer struct {
	t       *testing.T
	server  *httptest.Server
	fetches atomic.Int64
	down    atomic.Bool
	tokens  atomic.Pointer[JWT[string]]
}

const internalIssuer = "https://id.example.test/"

func newRotatingIssuer(t *testing.T, keys ...SigningKey) *rotatingIssuer {
	t.Helper()
	i := &rotatingIssuer{t: t}
	i.use(keys...)
	i.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i.fetches.Add(1)
		if i.down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		i.tokens.Load().JWKS().ServeHTTP(w, r)
	}))
	t.Cleanup(i.server.Close)
	return i
}

func (i *rotatingIssuer) use(keys ...SigningKey) {
	i.t.Helper()
	tokens, err := NewJWTWithKeys[string](keys, WithIssuer(internalIssuer))
	if err != nil {
		i.t.Fatalf("NewJWTWithKeys() = %v", err)
	}
	i.tokens.Store(tokens)
}

func (i *rotatingIssuer) sign() string {
	i.t.Helper()
	token, err := i.tokens.Load().Sign("user-1", time.Now().Add(time.Hour))
	if err != nil {
		i.t.Fatalf("Sign() = %v", err)
	}
	return token
}

func newTestKey(t *testing.T) SigningKey {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	return Ed25519Key(private)
}

// clock is the verifier's time for the key set. Tokens are still checked
// against the real time, which the tests do not move.
type clock struct{ at time.Time }

func (c *clock) now() time.Time { return c.at }

func newTestVerifier(t *testing.T, issuer *rotatingIssuer) (*Verifier[string], *clock) {
	t.Helper()
	verifier, err := NewVerifier[string](issuer.server.URL, internalIssuer)
	if err != nil {
		t.Fatalf("NewVerifier() = %v", err)
	}
	c := &clock{at: time.Now()}
	verifier.keySetNow = c.now
	return verifier, c
}

// The issuer starts signing with a key the verifier has never seen: the
// verifier fetches the set again and accepts the token. Tokens that name a
// key nobody has cannot make it fetch more than once per interval.
func TestAnUnknownKeyFetchesTheSetAgainAtMostOncePerInterval(t *testing.T) {
	t.Parallel()
	first, second := newTestKey(t), newTestKey(t)
	issuer := newRotatingIssuer(t, first)
	verifier, clock := newTestVerifier(t, issuer)
	ctx := t.Context()

	if _, err := verifier.Parse(ctx, issuer.sign()); err != nil {
		t.Fatalf("Parse() = %v", err)
	}

	// A flood of tokens with a key nobody has, right after a fetch.
	stranger, err := NewJWTWithKeys[string]([]SigningKey{newTestKey(t)}, WithIssuer(internalIssuer))
	if err != nil {
		t.Fatal(err)
	}
	forged, err := stranger.Sign("user-1", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if _, err := verifier.Parse(ctx, forged); err == nil {
			t.Fatal("Parse() of a token of an unknown key = nil, want an error")
		}
	}
	if got := issuer.fetches.Load(); got != 1 {
		t.Fatalf("the key set was fetched %d times, want only the first: the interval has not passed", got)
	}

	// The issuer rotates. Its new tokens are refused until the interval
	// allows a fetch, and accepted from then on.
	issuer.use(second, first)
	rotated := issuer.sign()
	if _, err := verifier.Parse(ctx, rotated); err == nil {
		t.Fatal("Parse() of a token of a new key inside the interval = nil, want an error")
	}
	clock.at = clock.at.Add(DefaultKeySetRefetchInterval)
	if _, err := verifier.Parse(ctx, rotated); err != nil {
		t.Fatalf("Parse() of a token of a new key after the interval = %v, want it accepted", err)
	}
	if got := issuer.fetches.Load(); got != 2 {
		t.Errorf("the key set was fetched %d times, want 2", got)
	}
}

// A key the issuer removes stops being accepted once the set is older than
// its TTL. If the issuer cannot be reached then, the keys held stay in use.
func TestTheKeySetIsFetchedAgainWhenItIsOld(t *testing.T) {
	t.Parallel()
	first, second := newTestKey(t), newTestKey(t)
	issuer := newRotatingIssuer(t, first)
	verifier, clock := newTestVerifier(t, issuer)
	ctx := t.Context()

	old := issuer.sign()
	if _, err := verifier.Parse(ctx, old); err != nil {
		t.Fatalf("Parse() = %v", err)
	}

	// The issuer is down when the set gets old: the key held still works.
	issuer.down.Store(true)
	clock.at = clock.at.Add(DefaultKeySetTTL)
	if _, err := verifier.Parse(ctx, old); err != nil {
		t.Errorf("Parse() with an old set and the issuer down = %v, want the key held to be used", err)
	}
	if got := issuer.fetches.Load(); got != 2 {
		t.Errorf("the key set was fetched %d times, want 2: the first and the one that failed", got)
	}

	// It comes back without the first key.
	issuer.down.Store(false)
	issuer.use(second)
	clock.at = clock.at.Add(DefaultKeySetRefetchInterval)
	if _, err := verifier.Parse(ctx, old); err == nil {
		t.Error("Parse() of a token of a key the issuer removed = nil, want an error")
	}
	if _, err := verifier.Parse(ctx, issuer.sign()); err != nil {
		t.Errorf("Parse() of a token of the key that replaced it = %v, want it accepted", err)
	}
}
