package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// The signature algorithms a [Verifier] can accept, for [WithAlgorithms].
const (
	// EdDSA is Ed25519: what [NewJWTWithKeys] signs with, and the default.
	EdDSA = algEdDSA
	// ES256 is ECDSA on P-256 with SHA-256.
	ES256 = algES256
	// RS256 is RSA PKCS #1 v1.5 with SHA-256, the default of most identity
	// providers. Keys under 2048 bits are refused.
	RS256 = algRS256
)

// Verifier defaults.
const (
	// DefaultKeySetTTL is how long a fetched key set is used before it is
	// fetched again.
	DefaultKeySetTTL = time.Hour

	// DefaultKeySetRefetchInterval is the least time between two fetches of
	// the key set. A token that names a key the verifier does not have
	// causes a fetch, and anyone can send such a token.
	DefaultKeySetRefetchInterval = time.Minute

	// keySetTimeout bounds a fetch made with the default client.
	keySetTimeout = 10 * time.Second

	// maxKeySetBytes caps the key set read from the issuer.
	maxKeySetBytes = 1 << 20
)

// ErrKeySetUnavailable: the verifier holds no key set and could not fetch
// one, so it cannot tell a valid token from a forged one. It is not the
// caller's fault: [Verifier.Authenticate] returns it as it is, which
// answers 500, and not as [ErrInvalidToken], which would tell clients to
// sign in again.
var ErrKeySetUnavailable = errors.New("auth: the key set could not be fetched")

// Doer sends the request that fetches the key set: an *http.Client, or the
// core's *httpclient.Client for its retries and its tracing.
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

type verifierConfig struct {
	audience   string
	algorithms []string
	client     Doer
	ttl        time.Duration
	refetch    time.Duration
}

// VerifierOption configures [NewVerifier].
type VerifierOption func(*verifierConfig)

// WithAudience requires the token's "aud" claim to name audience. Set it
// for an identity provider that issues tokens for several APIs: without it
// a token issued for another one is accepted here.
func WithAudience(audience string) VerifierOption {
	return func(c *verifierConfig) { c.audience = audience }
}

// WithAlgorithms replaces the algorithms a token may be signed with, [EdDSA]
// by default. Name the one the issuer signs with and no other.
func WithAlgorithms(algorithms ...string) VerifierOption {
	return func(c *verifierConfig) { c.algorithms = algorithms }
}

// WithKeySetClient replaces the client the key set is fetched with, an
// http.Client with a timeout of ten seconds by default.
func WithKeySetClient(client Doer) VerifierOption {
	return func(c *verifierConfig) { c.client = client }
}

// WithKeySetTTL replaces [DefaultKeySetTTL].
func WithKeySetTTL(ttl time.Duration) VerifierOption {
	return func(c *verifierConfig) { c.ttl = ttl }
}

// WithKeySetRefetchInterval replaces [DefaultKeySetRefetchInterval].
func WithKeySetRefetchInterval(interval time.Duration) VerifierOption {
	return func(c *verifierConfig) { c.refetch = interval }
}

// Verifier validates tokens that someone else signs, with the public keys
// they publish as a JSON Web Key Set: an identity provider, or another
// service built with [NewJWTWithKeys]. It never holds a key that signs.
//
//	users, err := auth.NewVerifier[string]("https://id.example.com/.well-known/jwks.json", "https://id.example.com/")
//	protected := router.Group("/v1", auth.Middleware(users))
//
// The key set is fetched at the first token and kept for [DefaultKeySetTTL].
// A token that names a key the set does not have causes one more fetch, at
// most once per [DefaultKeySetRefetchInterval], so a key the issuer adds is
// picked up without a restart. When a fetch fails the keys already held stay
// in use; with none held, tokens fail with [ErrKeySetUnavailable].
//
// It is safe for concurrent use.
type Verifier[S Subject] struct {
	url    string
	issuer string
	cfg    verifierConfig

	// keySetNow is the time the age of the key set is measured with.
	keySetNow func() time.Time

	// fetching is held by the goroutine that fetches the key set, so the
	// others wait for its result instead of fetching too.
	fetching chan struct{}

	mu sync.RWMutex
	// keys are the keys of the last set fetched, by ID.
	keys map[string]jwk
	// fetchedAt is when keys was fetched; attemptedAt when a fetch was last
	// tried, whether it worked or not.
	fetchedAt   time.Time
	attemptedAt time.Time
}

// NewVerifier returns a verifier of the tokens that issuer signs with the
// keys at jwksURL. A token must carry that issuer, an expiry and the ID of
// one of those keys, and be signed with one of the algorithms allowed.
//
// It does not fetch: an issuer that is down fails the first requests, not
// the start of the process.
func NewVerifier[S Subject](jwksURL, issuer string, opts ...VerifierOption) (*Verifier[S], error) {
	parsed, err := url.Parse(jwksURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil, errors.New("jwt: the key set URL must be an http or https URL")
	}
	if issuer == "" {
		return nil, errors.New("jwt: a verifier needs the issuer of the tokens it accepts")
	}

	cfg := verifierConfig{
		algorithms: []string{EdDSA},
		ttl:        DefaultKeySetTTL,
		refetch:    DefaultKeySetRefetchInterval,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.client == nil {
		cfg.client = &http.Client{Timeout: keySetTimeout}
	}
	if len(cfg.algorithms) == 0 {
		return nil, errors.New("jwt: a verifier needs at least one algorithm")
	}
	for _, alg := range cfg.algorithms {
		if alg != EdDSA && alg != ES256 && alg != RS256 {
			return nil, fmt.Errorf("jwt: a verifier cannot accept %q: the algorithms are EdDSA, ES256 and RS256", alg)
		}
	}
	if cfg.ttl <= 0 || cfg.refetch <= 0 {
		return nil, errors.New("jwt: the key set TTL and refetch interval must be positive")
	}

	return &Verifier[S]{url: jwksURL, issuer: issuer, cfg: cfg, keySetNow: time.Now, fetching: make(chan struct{}, 1)}, nil
}

// Parse validates token (without the "Bearer " prefix): its signature, by
// the key its header names, its algorithm, its issuer, its expiry, its
// audience when [WithAudience] is set, and that its subject is an S.
//
// ctx bounds the fetch of the key set, when one is needed.
func (v *Verifier[S]) Parse(ctx context.Context, token string) (*Claims[S], error) {
	if token == "" {
		return nil, errors.New("token is empty")
	}

	parserOpts := []jwt.ParserOption{
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithValidMethods(v.cfg.algorithms),
		jwt.WithIssuer(v.issuer),
	}
	if v.cfg.audience != "" {
		parserOpts = append(parserOpts, jwt.WithAudience(v.cfg.audience))
	}

	var registered tokenClaims
	if _, err := jwt.ParseWithClaims(token, &registered, func(t *jwt.Token) (any, error) {
		id, _ := t.Header[headerKeyID].(string)
		if id == "" {
			return nil, errors.New("token names no key")
		}
		key, err := v.key(ctx, id)
		if err != nil {
			return nil, err
		}
		return key.publicKey(t.Method.Alg())
	}, parserOpts...); err != nil {
		return nil, err
	}
	return claimsOf[S](registered)
}

// Authenticate reads an "Authorization: Bearer <token>" header, so a
// Verifier is an [Authenticator], with the same answers as [JWT]: the
// principal is a [KindUser], a request without the header is
// [ErrNoCredentials] and a token that does not validate is
// [ErrInvalidToken]. While no key set could be fetched at all the error is
// [ErrKeySetUnavailable].
func (v *Verifier[S]) Authenticate(r *http.Request) (Principal, error) {
	token, ok := bearerToken(r)
	if !ok {
		return Principal{}, ErrNoCredentials
	}

	claims, err := v.Parse(r.Context(), token)
	if errors.Is(err, ErrKeySetUnavailable) {
		return Principal{}, err
	}
	if err != nil {
		return Principal{}, ErrInvalidToken.WithCause(err)
	}
	return claims.principal(), nil
}

// key returns the key with the ID id, fetching the key set when it is not
// held, or is old, and a fetch is allowed.
func (v *Verifier[S]) key(ctx context.Context, id string) (jwk, error) {
	key, found, fetch := v.lookup(id)
	if found && !fetch {
		return key, nil
	}

	// One goroutine fetches. The others wait for it and look again: a key
	// that is missing may be in the set that is on its way.
	select {
	case v.fetching <- struct{}{}:
	case <-ctx.Done():
		return jwk{}, fmt.Errorf("%w: %w", ErrKeySetUnavailable, context.Cause(ctx))
	}
	defer func() { <-v.fetching }()

	var fetchErr error
	if key, found, fetch = v.lookup(id); fetch {
		fetchErr = v.fetch(ctx)
		key, found, _ = v.lookup(id)
	}
	switch {
	case found:
		// A key already held is used even when the set could not be
		// fetched again.
		return key, nil
	case fetchErr != nil && !v.hasKeySet():
		return jwk{}, fmt.Errorf("%w: %w", ErrKeySetUnavailable, fetchErr)
	default:
		return jwk{}, errUnknownKey
	}
}

func (v *Verifier[S]) hasKeySet() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return !v.fetchedAt.IsZero()
}

// lookup returns the key with the ID id, and whether the key set must be
// fetched before the answer can be trusted: when the key is not there or
// the set is older than its TTL, unless a fetch was tried too recently.
func (v *Verifier[S]) lookup(id string) (key jwk, found, fetch bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()

	now := v.keySetNow()
	key, found = v.keys[id]
	stale := v.fetchedAt.IsZero() || now.Sub(v.fetchedAt) >= v.cfg.ttl
	allowed := v.attemptedAt.IsZero() || now.Sub(v.attemptedAt) >= v.cfg.refetch
	return key, found, (!found || stale) && allowed
}

// fetch replaces the keys with the set the issuer publishes now. On an
// error the keys held stay as they are.
func (v *Verifier[S]) fetch(ctx context.Context) error {
	v.mu.Lock()
	v.attemptedAt = v.keySetNow()
	v.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.url, http.NoBody)
	if err != nil {
		return fmt.Errorf("fetch the key set: %w", err)
	}
	req.Header.Set("Accept", "application/jwk-set+json, application/json")

	resp, err := v.cfg.client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch the key set: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch the key set: the issuer answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeySetBytes+1))
	if err != nil {
		return fmt.Errorf("fetch the key set: %w", err)
	}
	if len(body) > maxKeySetBytes {
		return errors.New("fetch the key set: the answer is larger than a key set")
	}

	var set jwkSet
	if err := json.Unmarshal(body, &set); err != nil {
		return errors.New("fetch the key set: the answer is not a JSON Web Key Set")
	}

	keys := make(map[string]jwk, len(set.Keys))
	for _, key := range set.Keys {
		// A key without an ID cannot be named by a token, and the first of
		// two with the same ID wins: which one a token means must not
		// depend on the algorithm it claims.
		if _, ok := keys[key.ID]; key.ID == "" || ok {
			continue
		}
		keys[key.ID] = key
	}

	v.mu.Lock()
	v.keys = keys
	v.fetchedAt = v.keySetNow()
	v.mu.Unlock()
	return nil
}
