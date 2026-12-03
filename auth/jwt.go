// Package auth is Medusa's authentication battery: it establishes who sends
// a request and carries that [Principal] in the context, so every layer sees
// the caller.
//
//	tokens, err := auth.NewJWT[int64](cfg.Secret, auth.WithIssuer("my-api"))
//	token, err := tokens.Sign(user.ID, time.Now().Add(15*time.Minute))
//
//	protected := router.Group("/v1", auth.Middleware(tokens))
//	admin := protected.Group("/admin", auth.Require("admin"))
//
//	// anywhere below, with only a context.Context:
//	userID, ok := auth.SubjectFrom[int64](ctx)
//	caller, ok := auth.PrincipalFrom(ctx)
//
// A request authenticates with an [Authenticator]: a [JWT] for bearer tokens
// this service signs, with a secret ([NewJWT]) or with key pairs that rotate
// ([NewJWTWithKeys]); a [Verifier] for tokens another service or an identity
// provider signs; [APIKeys] for one key per client; or one of the
// application's own.
// [Middleware] tries several in order, so users and services can call the
// same routes. [Enrich] adds what only the application knows, such as the
// tenant the request acts in, and [Require] guards a route by scope.
//
// It is a separate module, so an app with its own authentication never
// downloads the JWT library.
package auth

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// headerKeyID is the header that names the key a token was signed with.
const headerKeyID = "kid"

// errUnknownKey: the token names a key that is not one of the verifier's.
var errUnknownKey = errors.New("token is signed with a key that is not known")

// Subject is what a token identifies: an int64 or a string ID.
type Subject interface {
	int64 | string
}

// Claims are the validated contents of a token.
type Claims[S Subject] struct {
	Subject S
	Scopes  []string
	Tenant  string
	// Session is the session the token belongs to, when it was signed
	// [WithSession]. Empty otherwise.
	Session   string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// tokenClaims is the token's payload: the registered claims, plus the scopes
// as OAuth 2 writes them (one space-separated "scope" string) and the tenant.
type tokenClaims struct {
	jwt.RegisteredClaims
	Scope  string `json:"scope,omitempty"`
	Tenant string `json:"tenant,omitempty"`
	// Session is the "sid" claim of OpenID Connect.
	Session string `json:"sid,omitempty"`
}

// SignOption adds to one token.
type SignOption func(*tokenClaims)

// WithScopes puts scopes in the token. Use it for what will not change while
// the token lives; what can be revoked sooner is better read per request, in
// [Enrich].
func WithScopes(scopes ...string) SignOption {
	return func(c *tokenClaims) { c.Scope = strings.Join(scopes, " ") }
}

// ForAudience names who the token is for, in its "aud" claim: the services
// that accept it. A [Verifier] built with [WithAudience] refuses a token
// that does not name it, so a token signed for one service cannot be
// replayed to another.
func ForAudience(audiences ...string) SignOption {
	return func(c *tokenClaims) { c.Audience = audiences }
}

// WithSession names the session the token belongs to, in its "sid" claim:
// the [Grant.Session] of the refresh token it was issued with. The
// principal of a request then says which of the user's sessions is asking
// ([Principal.Session]), which is what "sign out every other device" needs.
// It is an identifier, not a credential.
func WithSession(id string) SignOption {
	return func(c *tokenClaims) { c.Session = id }
}

// WithTenant binds the token to one tenant.
func WithTenant(tenant string) SignOption {
	return func(c *tokenClaims) { c.Tenant = tenant }
}

// JWT signs and parses tokens: HS256 with a shared secret ([NewJWT]), or
// EdDSA with key pairs that rotate ([NewJWTWithKeys]).
type JWT[S Subject] struct {
	// signer is the key new tokens are signed with.
	signer SigningKey
	// secret verifies HS256 tokens. Nil when no key is a secret.
	secret []byte
	// public verifies EdDSA tokens, by key ID.
	public map[string]ed25519.PublicKey
	// methods are the algorithms a token may name: those of the keys.
	methods []string
	jwks    []byte
	issuer  string
}

// Option configures a JWT.
type Option func(*options)

type options struct {
	issuer string
}

// WithIssuer stamps issuer on every token signed and rejects tokens from any
// other issuer, so a token minted by another service sharing the secret is
// not accepted here.
func WithIssuer(issuer string) Option {
	return func(o *options) { o.issuer = issuer }
}

// NewJWT returns a signer of HS256 tokens for secret, or an error when the
// secret is empty. Whoever verifies the tokens holds the secret that signs
// them, and it cannot change without refusing every token signed so far:
// [NewJWTWithKeys] has neither limit.
func NewJWT[S Subject](secret string, opts ...Option) (*JWT[S], error) {
	return NewJWTWithKeys[S]([]SigningKey{SecretKey(secret)}, opts...)
}

// NewJWTWithKeys returns a signer that holds several keys. The first one
// signs; every one verifies. That is what lets a key change while tokens of
// the previous one are still in use:
//
//	keys, err := auth.ParseKeys(cfg.PrivateKeys) // PEM blocks, the signing key first
//	tokens, err := auth.NewJWTWithKeys[int64](keys, auth.WithIssuer("my-api"))
//
// Tokens of an [Ed25519Key] are EdDSA and carry the key's ID, and
// [JWT.JWKS] publishes the public keys for whoever verifies them elsewhere
// ([NewVerifier]). To rotate, in three deploys: add the new key last, so
// every replica accepts it before any signs with it; move it first; remove
// the old one once its last token has expired.
//
// One [SecretKey] may be among them, for the move from [NewJWT]:
// {SecretKey, key} keeps signing HS256 and accepts both, {key, SecretKey}
// signs EdDSA and still accepts HS256, and {key} ends it.
//
// A token is verified only with the key its header names, by an algorithm
// one of the keys uses: "none", an algorithm of no key and an unknown key
// ID are refused.
func NewJWTWithKeys[S Subject](keys []SigningKey, opts ...Option) (*JWT[S], error) {
	if len(keys) == 0 {
		return nil, errors.New("jwt: at least one key is needed")
	}

	var o options
	for _, opt := range opts {
		opt(&o)
	}

	j := &JWT[S]{signer: keys[0], public: make(map[string]ed25519.PublicKey, len(keys)), issuer: o.issuer}
	for _, key := range keys {
		if err := key.validate(); err != nil {
			return nil, err
		}
		switch key.alg {
		case algHS256:
			if j.secret != nil {
				return nil, errors.New("jwt: only one of the keys can be a secret")
			}
			j.secret = key.secret
		default:
			if _, ok := j.public[key.id]; ok {
				return nil, fmt.Errorf("jwt: the key %s is given twice", key.id)
			}
			j.public[key.id] = key.public()
		}
		if !slices.Contains(j.methods, key.alg) {
			j.methods = append(j.methods, key.alg)
		}
	}

	jwks, err := encodeJWKS(keys)
	if err != nil {
		return nil, fmt.Errorf("jwt: encode the key set: %w", err)
	}
	j.jwks = jwks
	return j, nil
}

// JWKS serves the public keys as a JSON Web Key Set (RFC 7517), for the
// services that verify this one's tokens. Mount it where they look:
//
//	router.GET("/.well-known/jwks.json", gin.WrapH(tokens.JWKS()))
//
// Clients may cache the answer for five minutes. A secret is never in it:
// with [NewJWT] the set is empty.
func (j *JWT[S]) JWKS() http.Handler {
	return jwksHandler(j.jwks)
}

// MustNewJWT is NewJWT for tests and fixed configurations. It panics on an
// empty secret.
func MustNewJWT[S Subject](secret string, opts ...Option) *JWT[S] {
	j, err := NewJWT[S](secret, opts...)
	if err != nil {
		panic(err)
	}
	return j
}

// Sign returns a token for subject that expires at expiresAt.
func (j *JWT[S]) Sign(subject S, expiresAt time.Time, opts ...SignOption) (string, error) {
	now := time.Now()

	claims := tokenClaims{RegisteredClaims: jwt.RegisteredClaims{
		Subject:   formatSubject(subject),
		Issuer:    j.issuer,
		ExpiresAt: jwt.NewNumericDate(expiresAt),
		IssuedAt:  jwt.NewNumericDate(now),
		NotBefore: jwt.NewNumericDate(now),
	}}
	for _, opt := range opts {
		opt(&claims)
	}

	var (
		token *jwt.Token
		key   any
	)
	switch j.signer.alg {
	case algHS256:
		token, key = jwt.NewWithClaims(jwt.SigningMethodHS256, claims), j.signer.secret
	default:
		token, key = jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims), j.signer.private
		token.Header[headerKeyID] = j.signer.id
	}

	signed, err := token.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("sign token: %w", err)
	}
	return signed, nil
}

// Parse validates token (without the "Bearer " prefix): its signature, by
// the key and the algorithm its header names, its expiry, its issuer when
// WithIssuer is set, and that its subject is an S.
func (j *JWT[S]) Parse(token string) (*Claims[S], error) {
	if token == "" {
		return nil, errors.New("token is empty")
	}

	parserOpts := []jwt.ParserOption{
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithValidMethods(j.methods),
	}
	if j.issuer != "" {
		parserOpts = append(parserOpts, jwt.WithIssuer(j.issuer))
	}

	var registered tokenClaims
	if _, err := jwt.ParseWithClaims(token, &registered, j.verificationKey, parserOpts...); err != nil {
		return nil, err
	}
	return claimsOf[S](registered)
}

// verificationKey returns the key a token says it was signed with. The
// algorithm decides the kind of key and the key ID which one, so a token
// cannot have one key checked as if it were of another kind.
func (j *JWT[S]) verificationKey(token *jwt.Token) (any, error) {
	id, _ := token.Header[headerKeyID].(string)

	if token.Method.Alg() == algHS256 {
		// There is one secret at most, so a key ID has nothing to choose:
		// the signature decides.
		if j.secret == nil {
			return nil, errUnknownKey
		}
		return j.secret, nil
	}

	public, ok := j.public[id]
	if !ok {
		return nil, errUnknownKey
	}
	return public, nil
}

// claimsOf turns a validated payload into Claims.
func claimsOf[S Subject](registered tokenClaims) (*Claims[S], error) {
	subject, err := parseSubject[S](registered.Subject)
	if err != nil {
		return nil, err
	}

	claims := &Claims[S]{
		Subject:   subject,
		Scopes:    strings.Fields(registered.Scope),
		Tenant:    registered.Tenant,
		Session:   registered.Session,
		ExpiresAt: registered.ExpiresAt.Time,
	}
	if registered.IssuedAt != nil {
		claims.IssuedAt = registered.IssuedAt.Time
	}
	return claims, nil
}

// Authenticate reads an "Authorization: Bearer <token>" header, so a JWT is
// an [Authenticator]. The principal is a [KindUser] with the token's subject,
// scopes and tenant. A request without the header is [ErrNoCredentials]; a
// token that does not validate is [ErrInvalidToken], with the reason as its
// cause.
func (j *JWT[S]) Authenticate(r *http.Request) (Principal, error) {
	token, ok := bearerToken(r)
	if !ok {
		return Principal{}, ErrNoCredentials
	}

	claims, err := j.Parse(token)
	if err != nil {
		return Principal{}, ErrInvalidToken.WithCause(err)
	}
	return claims.principal(), nil
}

// bearerToken returns the token of an "Authorization: Bearer <token>"
// header, and false when the request has none.
func bearerToken(r *http.Request) (string, bool) {
	header := r.Header.Get("Authorization")
	if header == "" {
		return "", false
	}

	scheme, token, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "bearer") {
		// Another scheme (Basic, a custom one) is another authenticator's.
		return "", false
	}
	return strings.TrimSpace(token), true
}

// principal is the caller a token's claims describe.
func (c *Claims[S]) principal() Principal {
	return Principal{
		Kind:    KindUser,
		Subject: formatSubject(c.Subject),
		Tenant:  c.Tenant,
		Scopes:  c.Scopes,
		Session: c.Session,
		Method:  MethodJWT,
	}
}

func formatSubject[S Subject](subject S) string {
	switch v := any(subject).(type) {
	case int64:
		return strconv.FormatInt(v, 10)
	default:
		return any(subject).(string)
	}
}

func parseSubject[S Subject](raw string) (S, error) {
	var zero S
	if raw == "" {
		return zero, errors.New("token has no subject")
	}

	switch any(zero).(type) {
	case int64:
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return zero, errors.New("token subject is not an integer ID")
		}
		return any(id).(S), nil
	default:
		return any(raw).(S), nil
	}
}
