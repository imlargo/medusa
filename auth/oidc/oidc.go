// Package oidc signs users in at an identity provider: any OpenID Connect
// issuer, Google, Microsoft, and GitHub over OAuth2. It runs the
// authorization code flow with PKCE (S256), checks the state and the nonce,
// verifies the ID token, and returns who signed in as an [Identity].
//
// It does not keep users or sessions. An application starts a sign-in,
// keeps the [Flow] until the provider sends the browser back, and decides
// what an Identity means for its accounts:
//
//	google, err := oidc.Google(ctx, oidc.Config{
//	    ClientID:     cfg.GoogleClientID,
//	    ClientSecret: cfg.GoogleClientSecret,
//	    RedirectURL:  "https://api.example.com/v1/auth/oidc/google/callback",
//	})
//
//	// start: send the browser to the provider
//	redirect, flow := google.Begin()
//	// keep flow where only this browser can bring it back, then redirect
//
//	// callback: the provider sent the browser back
//	identity, err := google.Finish(ctx, flow, r.URL.Query())
//
// The Flow must be tied to the browser that started it, for example kept
// on the server under a key that a cookie of that browser holds. A flow
// that any browser can complete lets someone sign a victim in to an account
// of their own.
//
// Never link an Identity to an existing account by its email unless
// [Identity.EmailVerified] is true and the account's own address is
// verified too: an address nobody checked is a way to take an account over.
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/imlargo/medusa/apperr"
)

var (
	// ErrInvalidCallback: the request that came back from the provider does
	// not belong to the sign-in it claims to complete. The state is missing
	// or is another flow's, or there is no code. The user starts again.
	ErrInvalidCallback = apperr.Invalid("oidc.invalid_callback", "the sign-in could not be completed: start it again")

	// ErrSignInRefused: the provider sent the browser back without a
	// sign-in, usually because the user declined.
	ErrSignInRefused = apperr.PermissionDenied("oidc.sign_in_refused", "the sign-in was not completed at the provider")

	// ErrSignInFailed: the provider did not confirm the sign-in. It refused
	// the code, or what it returned does not verify: the ID token's
	// signature, issuer, audience, expiry or nonce.
	ErrSignInFailed = apperr.Unauthenticated("oidc.sign_in_failed", "the provider did not confirm the sign-in")

	// ErrProviderUnavailable: the provider could not be reached. The same
	// sign-in may work later.
	ErrProviderUnavailable = apperr.New(apperr.KindUnavailable, "oidc.provider_unavailable", "the sign-in provider is not answering: try again")
)

// DefaultTimeout bounds each call to the provider.
const DefaultTimeout = 10 * time.Second

// Identity is who a provider says signed in.
type Identity struct {
	// Provider is the name the provider was built with: "google".
	Provider string

	// Subject identifies the user at the provider, and never changes.
	// Provider and Subject together are what an account is linked to: an
	// email can change hands, a subject cannot.
	Subject string

	// Email is the user's address at the provider. It may be empty.
	Email string

	// EmailVerified is true only when the provider says it checked that
	// the user controls Email. An address that is not verified says nothing
	// about who the user is.
	EmailVerified bool

	// Name is what the provider calls the user, for display. It may be
	// empty.
	Name string
}

// Config is what the provider issued to the application, and where it sends
// the browser back.
type Config struct {
	ClientID string

	// ClientSecret may be empty for a public client: PKCE is always used.
	ClientSecret string

	// RedirectURL is the application's callback, exactly as registered at
	// the provider.
	RedirectURL string

	// Scopes are asked for besides the ones a sign-in needs.
	Scopes []string
}

// Flow is one sign-in in progress: what [Provider.Begin] generated and
// [Provider.Finish] needs back. It is plain data and marshals to JSON.
//
// Keep it for the few minutes a sign-in takes, where only the browser that
// started it can bring it back, and use it once.
type Flow struct {
	// State is sent to the provider and comes back in the callback.
	State string `json:"state"`

	// Nonce is put in the ID token by the provider. Empty for GitHub, which
	// issues none.
	Nonce string `json:"nonce,omitempty"`

	// Verifier is the PKCE secret: its hash went to the provider, and the
	// code is only exchanged with it.
	Verifier string `json:"verifier"`
}

// Provider signs users in at one identity provider. It is safe for
// concurrent use.
type Provider struct {
	name   string
	oauth  oauth2.Config
	client *http.Client

	// verifier checks ID tokens. nil for a provider that issues none.
	verifier *gooidc.IDTokenVerifier

	// emailVerified says whether the provider checked the email of an ID
	// token's claims.
	emailVerified func(claims idClaims) bool

	// identify asks the provider who signed in, when no ID token says.
	identify func(ctx context.Context, token *oauth2.Token) (Identity, error)
}

// Option configures a Provider.
type Option func(*Provider)

// WithHTTPClient replaces the client the provider is called with. The
// default has a timeout of [DefaultTimeout]; a client given here needs one.
func WithHTTPClient(client *http.Client) Option {
	return func(p *Provider) { p.client = client }
}

// New discovers the OpenID Connect issuer at issuer and returns a provider
// that signs users in there. name is the application's name for it, the
// Provider of every [Identity] it returns.
//
// It calls the issuer once, for its configuration: an issuer that is down
// fails here and not at the first sign-in.
func New(ctx context.Context, name, issuer string, cfg Config, opts ...Option) (*Provider, error) {
	return discover(ctx, name, issuer, cfg, func(claims idClaims) bool { return bool(claims.EmailVerified) }, opts)
}

func discover(ctx context.Context, name, issuer string, cfg Config, emailVerified func(idClaims) bool, opts []Option) (*Provider, error) {
	p, err := newProvider(name, cfg, opts)
	if err != nil {
		return nil, err
	}

	discovered, err := gooidc.NewProvider(gooidc.ClientContext(ctx, p.client), issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc: discover %s at %s: %w", name, issuer, err)
	}
	p.oauth.Endpoint = discovered.Endpoint()
	p.oauth.Scopes = withScopes(cfg, gooidc.ScopeOpenID, "email", "profile")
	p.verifier = discovered.Verifier(&gooidc.Config{ClientID: cfg.ClientID})
	p.emailVerified = emailVerified
	return p, nil
}

func newProvider(name string, cfg Config, opts []Option) (*Provider, error) {
	if name == "" {
		return nil, errors.New("oidc: a provider needs a name")
	}
	if cfg.ClientID == "" {
		return nil, fmt.Errorf("oidc: %s needs a client ID", name)
	}
	redirect, err := url.Parse(cfg.RedirectURL)
	if err != nil || !redirect.IsAbs() || redirect.Host == "" {
		return nil, fmt.Errorf("oidc: %s needs an absolute redirect URL", name)
	}

	p := &Provider{
		name: name,
		oauth: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURL:  cfg.RedirectURL,
		},
		client: &http.Client{Timeout: DefaultTimeout},
	}
	for _, opt := range opts {
		opt(p)
	}
	if p.client == nil {
		return nil, fmt.Errorf("oidc: %s was given a nil HTTP client", name)
	}
	return p, nil
}

// withScopes returns the scopes a sign-in needs, then the ones the
// application added, each once.
func withScopes(cfg Config, needed ...string) []string {
	scopes := slices.Clone(needed)
	for _, scope := range cfg.Scopes {
		if scope != "" && !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

// Name returns the name the provider was built with.
func (p *Provider) Name() string { return p.name }

// Begin starts a sign-in: it returns the URL to send the browser to and the
// Flow to keep until the provider sends it back. Each call is a new
// sign-in, with its own state, nonce and PKCE verifier.
func (p *Provider) Begin() (redirectURL string, flow Flow) {
	flow = Flow{
		// 130 bits from crypto/rand, each.
		State:    rand.Text(),
		Verifier: oauth2.GenerateVerifier(),
	}
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(flow.Verifier)}
	if p.verifier != nil {
		flow.Nonce = rand.Text()
		opts = append(opts, gooidc.Nonce(flow.Nonce))
	}
	return p.oauth.AuthCodeURL(flow.State, opts...), flow
}

// Finish completes the sign-in flow started, with the query the provider
// sent the browser back with, and returns who signed in.
//
// A callback that is not this flow's is [ErrInvalidCallback], and the
// provider is not called. A sign-in the user declined is
// [ErrSignInRefused]; one the provider does not confirm, or whose ID token
// does not verify, is [ErrSignInFailed]; a provider that cannot be reached
// is [ErrProviderUnavailable]. The cause of each is for the log.
func (p *Provider) Finish(ctx context.Context, flow Flow, callback url.Values) (Identity, error) {
	if flow.State == "" || flow.Verifier == "" || !same(callback.Get("state"), flow.State) {
		return Identity{}, ErrInvalidCallback
	}
	if reason := callback.Get("error"); reason != "" {
		// The reason is whatever the query says: for the log, never shown.
		return Identity{}, ErrSignInRefused.WithCause(fmt.Errorf("oidc: %s sent back the error %q", p.name, reason))
	}
	code := callback.Get("code")
	if code == "" {
		return Identity{}, ErrInvalidCallback
	}

	ctx = gooidc.ClientContext(ctx, p.client)
	token, err := p.oauth.Exchange(ctx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		return Identity{}, p.classify("exchange the code", err)
	}

	var identity Identity
	if p.verifier != nil {
		identity, err = p.fromIDToken(ctx, flow, token)
	} else {
		identity, err = p.identify(ctx, token)
	}
	if err != nil {
		return Identity{}, err
	}
	if identity.Subject == "" {
		return Identity{}, ErrSignInFailed.WithCause(fmt.Errorf("oidc: %s did not say who signed in", p.name))
	}
	identity.Provider = p.name
	identity.Email = strings.TrimSpace(identity.Email)
	if identity.Email == "" {
		identity.EmailVerified = false
	}
	return identity, nil
}

// classify tells a provider that answered no from one that did not answer.
func (p *Provider) classify(op string, err error) error {
	err = fmt.Errorf("oidc: %s at %s: %w", op, p.name, err)
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) {
		return ErrSignInFailed.WithCause(err)
	}
	return ErrProviderUnavailable.WithCause(err)
}

// idClaims are the claims of an ID token an Identity is read from.
type idClaims struct {
	Email         string   `json:"email"`
	EmailVerified flexBool `json:"email_verified"`
	Name          string   `json:"name"`

	// DomainVerified is Microsoft's "xms_edov": the owner of the email's
	// domain was verified.
	DomainVerified flexBool `json:"xms_edov"`
}

// flexBool is a boolean claim that some providers send as a string.
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	switch strings.Trim(string(data), `"`) {
	case "true":
		*b = true
	default:
		*b = false
	}
	return nil
}

var _ json.Unmarshaler = (*flexBool)(nil)

func (p *Provider) fromIDToken(ctx context.Context, flow Flow, token *oauth2.Token) (Identity, error) {
	raw, _ := token.Extra("id_token").(string)
	if raw == "" {
		return Identity{}, ErrSignInFailed.WithCause(fmt.Errorf("oidc: %s returned no ID token", p.name))
	}
	// Signature, issuer, audience and expiry.
	idToken, err := p.verifier.Verify(ctx, raw)
	if err != nil {
		return Identity{}, ErrSignInFailed.WithCause(fmt.Errorf("oidc: verify the ID token of %s: %w", p.name, err))
	}
	// The nonce ties the token to this flow: one issued for another sign-in
	// is not accepted here.
	if flow.Nonce == "" || !same(idToken.Nonce, flow.Nonce) {
		return Identity{}, ErrSignInFailed.WithCause(fmt.Errorf("oidc: the ID token of %s is for another sign-in", p.name))
	}

	var claims idClaims
	if err := idToken.Claims(&claims); err != nil {
		return Identity{}, ErrSignInFailed.WithCause(fmt.Errorf("oidc: read the ID token of %s: %w", p.name, err))
	}
	return Identity{
		Subject:       idToken.Subject,
		Email:         claims.Email,
		EmailVerified: p.emailVerified(claims),
		Name:          claims.Name,
	}, nil
}

// same compares two secrets without telling, by the time it takes, where
// they differ.
func same(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
