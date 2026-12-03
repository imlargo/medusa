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

	"github.com/imlargo/medusa/apperr"
)

// Algorithm is a signature algorithm a [Verifier] can accept, for
// [WithAlgorithms].
type Algorithm string

const (
	// EdDSA is Ed25519: what [NewJWTWithKeys] signs with, and the default.
	EdDSA Algorithm = algEdDSA
	// ES256 is ECDSA on P-256 with SHA-256.
	ES256 Algorithm = algES256
	// RS256 is RSA PKCS #1 v1.5 with SHA-256, the default of most identity
	// providers. Keys under 2048 bits are refused.
	RS256 Algorithm = algRS256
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

	// DefaultClockSkew is how far the clock of the issuer and the clock of
	// the verifier may differ. A token is accepted that long before it is
	// valid and after it expired.
	DefaultClockSkew = 30 * time.Second

	// keySetTimeout bounds one fetch of the key set, whatever client makes
	// it.
	keySetTimeout = 10 * time.Second

	// maxKeySetBytes caps the key set read from the issuer.
	maxKeySetBytes = 1 << 20
)

// ErrKeySetUnavailable: the verifier holds no key set and could not fetch
// one, so it cannot tell a valid token from a forged one. It is not the
// caller's fault: it answers 503, for the client to try again, and not
// [ErrInvalidToken], which tells a client to sign in again.
var ErrKeySetUnavailable = apperr.New(apperr.KindUnavailable, "auth.key_set_unavailable", "the request could not be authenticated right now, retry later")

// HTTPClient sends the request that fetches the key set: an *http.Client,
// or the core's *httpclient.Client for its retries and its tracing.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

type verifierConfig struct {
	audience   string
	algorithms []Algorithm
	client     HTTPClient
	ttl        time.Duration
	refetch    time.Duration
	skew       time.Duration
}

// VerifierOption configures [NewVerifier].
type VerifierOption func(*verifierConfig)

// WithAudience requires the token's "aud" claim to name audience. Set it
// for an issuer that signs tokens for several APIs: without it a token
// issued for another one is accepted here. A [JWT] names the audience of a
// token with [ForAudience].
func WithAudience(audience string) VerifierOption {
	return func(c *verifierConfig) { c.audience = audience }
}

// WithAlgorithms replaces the algorithms a token may be signed with, [EdDSA]
// by default. Name the one the issuer signs with and no other.
func WithAlgorithms(algorithms ...Algorithm) VerifierOption {
	return func(c *verifierConfig) { c.algorithms = algorithms }
}

// WithKeySetClient replaces the client the key set is fetched with, an
// http.Client by default. A fetch is given ten seconds whatever the client.
func WithKeySetClient(client HTTPClient) VerifierOption {
	return func(c *verifierConfig) { c.client = client }
}

// WithClockSkew replaces [DefaultClockSkew]. Zero accepts none.
func WithClockSkew(skew time.Duration) VerifierOption {
	return func(c *verifierConfig) { c.skew = skew }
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
// picked up without a restart. When a fetch fails, or returns no key, the
// keys already held stay in use, for as long as the issuer cannot be
// reached. Until a first set is held, tokens fail with
// [ErrKeySetUnavailable].
//
// The issuer has to stamp its tokens: a [JWT] built without [WithIssuer]
// signs tokens no Verifier accepts. Use an https URL outside development:
// whoever answers at that URL decides which keys are trusted.
//
// A Verifier and a [JWT] both read the bearer token, so [Middleware] given
// the two never reaches the second. To accept the tokens of both for a
// while, as when an issuer moves from a secret to key pairs, try one and
// then the other in an [AuthenticatorFunc]:
//
//	both := auth.AuthenticatorFunc(func(r *http.Request) (auth.Principal, error) {
//	    principal, err := verifier.Authenticate(r)
//	    if errors.Is(err, auth.ErrInvalidToken) {
//	        return legacy.Authenticate(r)
//	    }
//	    return principal, err
//	})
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
	// tried, whether it worked or not; fetchErr why the last one failed,
	// nil if it did not.
	fetchedAt   time.Time
	attemptedAt time.Time
	fetchErr    error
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
		algorithms: []Algorithm{EdDSA},
		ttl:        DefaultKeySetTTL,
		refetch:    DefaultKeySetRefetchInterval,
		skew:       DefaultClockSkew,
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
	if cfg.skew < 0 {
		return nil, errors.New("jwt: the clock skew cannot be negative")
	}

	return &Verifier[S]{url: jwksURL, issuer: issuer, cfg: cfg, keySetNow: time.Now, fetching: make(chan struct{}, 1)}, nil
}

// Parse validates token (without the "Bearer " prefix): its signature, by
// the key its header names, its algorithm, its issuer, its expiry, its
// audience when [WithAudience] is set, and that its subject is an S.
//
// When the key set has to be fetched, ctx bounds how long this call waits
// for it. The fetch itself goes on for the callers after this one.
func (v *Verifier[S]) Parse(ctx context.Context, token string) (*Claims[S], error) {
	if token == "" {
		return nil, errors.New("token is empty")
	}

	methods := make([]string, len(v.cfg.algorithms))
	for i, alg := range v.cfg.algorithms {
		methods[i] = string(alg)
	}
	parserOpts := []jwt.ParserOption{
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithValidMethods(methods),
		jwt.WithIssuer(v.issuer),
		jwt.WithLeeway(v.cfg.skew),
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
	if unavailable, ok := errors.AsType[*apperr.Error](err); ok && errors.Is(unavailable, ErrKeySetUnavailable) {
		return Principal{}, unavailable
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

	// One goroutine fetches at a time.
	if found {
		// The key is held and only old: whoever gets to fetch does, and
		// the others go on with the key instead of waiting behind it.
		select {
		case v.fetching <- struct{}{}:
		default:
			return key, nil
		}
	} else {
		// The key is missing and may be in the set that is on its way:
		// wait for it, as long as the caller does.
		select {
		case v.fetching <- struct{}{}:
		case <-ctx.Done():
			// The set that was on its way may have held the key: nothing
			// can be said about the token, whatever keys are held.
			return jwk{}, ErrKeySetUnavailable.WithCause(context.Cause(ctx))
		}
	}
	defer func() { <-v.fetching }()

	if _, _, fetch = v.lookup(id); fetch {
		v.fetch(ctx)
	}
	if key, found, _ = v.lookup(id); found {
		// A key already held is used even when the set could not be
		// fetched again.
		return key, nil
	}
	return jwk{}, v.missing()
}

// missing is the error for a key the verifier does not have: the token
// names a key nobody published, unless there is no key set at all, where
// nothing can be said about the token.
func (v *Verifier[S]) missing() error {
	v.mu.RLock()
	defer v.mu.RUnlock()

	if !v.fetchedAt.IsZero() {
		return errUnknownKey
	}
	return ErrKeySetUnavailable.WithCause(v.fetchErr)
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

// fetch replaces the keys with the set the issuer publishes now, and
// records how it went. On an error the keys held stay as they are.
func (v *Verifier[S]) fetch(ctx context.Context) {
	v.mu.Lock()
	v.attemptedAt = v.keySetNow()
	v.mu.Unlock()

	// The set is for every request, not for the one that happened to ask:
	// a caller that goes away must not take the fetch with it, or anyone
	// could keep the keys from arriving by hanging up.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keySetTimeout)
	defer cancel()
	keys, err := v.download(ctx)

	v.mu.Lock()
	defer v.mu.Unlock()
	v.fetchErr = err
	if err == nil {
		v.keys = keys
		v.fetchedAt = v.keySetNow()
	}
}

// download returns the keys the issuer publishes, by ID.
func (v *Verifier[S]) download(ctx context.Context) (map[string]jwk, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("fetch the key set: %w", err)
	}
	req.Header.Set("Accept", "application/jwk-set+json, application/json")

	resp, err := v.cfg.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch the key set: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch the key set: the issuer answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeySetBytes+1))
	if err != nil {
		return nil, fmt.Errorf("fetch the key set: %w", err)
	}
	if len(body) > maxKeySetBytes {
		return nil, errors.New("fetch the key set: the answer is larger than a key set")
	}

	var set jwkSet
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, errors.New("fetch the key set: the answer is not a JSON Web Key Set")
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
	if len(keys) == 0 {
		// An issuer always has a key. An empty set is an error page or a
		// proxy answering in its place, and must not take the keys held.
		return nil, errors.New("fetch the key set: the answer holds no key with an ID")
	}
	return keys, nil
}
