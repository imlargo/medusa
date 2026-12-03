package account

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/imlargo/medusa/api"
	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/auth/oidc"
)

const (
	// SignInFlowTTL is how long someone has to sign in at the provider
	// once sent there.
	SignInFlowTTL = 10 * time.Minute

	// SignInCodeTTL is how long the code a sign-in ends with can be traded
	// for a session. The page that receives it trades it at once.
	SignInCodeTTL = time.Minute

	// signInCookie names the cookie that ties a sign-in to the browser
	// that started it, and providersPath is where it is sent back: the
	// routes of this file and no other. Over https it has the __Secure-
	// prefix, which keeps a page served without TLS, on this host or on a
	// sibling of it, from planting one.
	signInCookie       = "signin_flow"
	secureCookiePrefix = "__Secure-"
	providersPath      = "/v1/auth/providers"

	// ProviderParam is the path parameter that names the provider.
	ProviderParam = "provider"

	// The query parameters of Start.
	challengeParam = "challenge"
	intentParam    = "intent"

	// IntentSignIn and IntentLink are what a sign-in at a provider can be
	// started for. Its code is traded only for that.
	IntentSignIn = "signin"
	IntentLink   = "link"

	// challengeLength is the length of a SHA-256 in unpadded base64url.
	challengeLength = 43
)

// OneTimeStore keeps a value until it is read, once. The redis battery's
// OneTime and the postgres battery's onetime.Store are shared by every
// replica; auth.NewMemoryTicketStore is one for a single replica.
type OneTimeStore interface {
	Put(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Take(ctx context.Context, key string) (value []byte, found bool, err error)
}

// ProviderHandler serves the sign-in at identity providers.
//
// The browser goes to Start, to the provider, and back to Callback, which
// sends it on to the frontend with a code in the URL's fragment. No token
// is ever in a URL: the frontend trades the code, once and within a
// minute, for a session (Exchange), or for a link between the provider
// account and the account that is signed in (Link).
//
// Two things tie the whole of it to one browser. A cookie ties Callback to
// the browser that went through Start. And the frontend starts with the
// hash of a secret it keeps (the challenge) and trades the code with the
// secret itself (the verifier), so a code is worth nothing to a page that
// did not start the sign-in: without that, someone could sign in as
// themselves and send a victim's browser to the landing URL, to sign the
// victim in to their account or to have a signed-in victim link it.
type ProviderHandler struct {
	service   *Service
	providers map[string]*oidc.Provider
	store     OneTimeStore
	logger    *slog.Logger

	// landing is the page of the frontend the browser ends on.
	landing string

	// secureCookie is off only where the API is served over plain http, on
	// a developer's machine.
	secureCookie bool
}

// NewProviderHandler signs users in at providers, by the name each was
// built with. store keeps the sign-ins in progress and the codes not yet
// traded. landing is the page of the frontend that receives the code, and
// secureCookie says whether the API is served over https.
func NewProviderHandler(service *Service, providers []*oidc.Provider, store OneTimeStore, logger *slog.Logger, landing string, secureCookie bool) *ProviderHandler {
	byName := make(map[string]*oidc.Provider, len(providers))
	for _, provider := range providers {
		byName[provider.Name()] = provider
	}
	return &ProviderHandler{
		service:      service,
		providers:    byName,
		store:        store,
		logger:       logger,
		landing:      landing,
		secureCookie: secureCookie,
	}
}

// signIn is a sign-in in progress, as it is kept between Start and
// Callback.
type signIn struct {
	Flow oidc.Flow `json:"flow"`
	// Challenge and Intent are what the frontend started with: the code
	// this ends with is traded only with the challenge's secret, and only
	// for the intent.
	Challenge string `json:"challenge"`
	Intent    string `json:"intent"`
}

// vouchedSignIn is who signed in at a provider, as it waits under a code
// for the frontend. The app's own type, not the battery's: codes in flight
// during a deploy keep their meaning.
type vouchedSignIn struct {
	Provider      string `json:"provider"`
	Subject       string `json:"subject"`
	Email         string `json:"email,omitempty"`
	EmailVerified bool   `json:"email_verified,omitempty"`
	Name          string `json:"name,omitempty"`
	Challenge     string `json:"challenge"`
	Intent        string `json:"intent"`
}

// validChallenge reports whether s is written like the SHA-256 of a
// verifier, in base64url without padding.
func validChallenge(s string) bool {
	if len(s) != challengeLength {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil
}

// answers reports whether verifier is the secret challenge was made from.
func answers(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// Keys of the store. Each is the hash of the secret the browser holds, so
// what the store keeps opens nothing by itself.
func flowKey(cookie string) string { return "flow:" + hashOf(cookie) }
func codeKey(code string) string   { return "code:" + hashOf(code) }

func hashOf(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// Start sends the browser to the provider to sign in:
// GET /v1/auth/providers/{provider}/start?challenge=...&intent=signin|link
//
// challenge is the SHA-256, in base64url without padding, of a random
// verifier the frontend keeps where only its own pages read it, such as
// sessionStorage. intent is what the code will be traded for, a sign-in
// when it is left out.
//
// It is a page the browser navigates to, not a call: every way it ends is
// a redirect, to the provider or back to the frontend with the error.
func (h *ProviderHandler) Start() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		name := c.Param(ProviderParam)

		provider, ok := h.providers[name]
		if !ok {
			h.land(c, name, "", ErrProviderUnknown)
			return
		}
		challenge, intent := c.Query(challengeParam), c.DefaultQuery(intentParam, IntentSignIn)
		if !validChallenge(challenge) || (intent != IntentSignIn && intent != IntentLink) {
			h.land(c, name, "", ErrInvalidSignInStart)
			return
		}
		redirect, flow, err := provider.Begin(ctx)
		if err != nil {
			h.land(c, name, "", err)
			return
		}

		stored, err := json.Marshal(signIn{Flow: flow, Challenge: challenge, Intent: intent})
		if err != nil {
			h.land(c, name, "", err)
			return
		}
		// The cookie is what makes the callback this browser's: the flow is
		// kept under it, and a callback without it finds nothing.
		cookie := rand.Text()
		if err := h.store.Put(ctx, flowKey(cookie), stored, SignInFlowTTL); err != nil {
			h.land(c, name, "", err)
			return
		}
		h.setCookie(c, cookie, int(SignInFlowTTL.Seconds()))

		noStore(c)
		c.Redirect(http.StatusFound, redirect)
	}
}

// Callback is where the provider sends the browser back:
// GET /v1/auth/providers/{provider}/callback
//
// It ends the sign-in at the provider and sends the browser to the
// frontend with a code for who signed in, or with the error.
func (h *ProviderHandler) Callback() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		name := c.Param(ProviderParam)

		provider, ok := h.providers[name]
		if !ok {
			h.land(c, name, "", ErrProviderUnknown)
			return
		}

		// Whatever follows, this sign-in is over: the flow is read once.
		cookie, err := c.Cookie(h.cookieName())
		h.setCookie(c, "", -1)
		if err != nil || cookie == "" {
			h.land(c, name, "", oidc.ErrInvalidCallback)
			return
		}
		stored, found, err := h.store.Take(ctx, flowKey(cookie))
		if err != nil {
			h.land(c, name, "", err)
			return
		}
		var started signIn
		if !found || json.Unmarshal(stored, &started) != nil {
			h.land(c, name, "", oidc.ErrInvalidCallback)
			return
		}

		// Finish refuses a flow that began at another provider.
		who, err := provider.Finish(ctx, started.Flow, c.Request.URL.Query())
		if err != nil {
			h.land(c, name, "", err)
			return
		}

		// Who signed in waits under a code, for the minute the frontend
		// needs to come with the verifier.
		vouched, err := json.Marshal(vouchedSignIn{
			Provider:      who.Provider,
			Subject:       who.Subject,
			Email:         who.Email,
			EmailVerified: who.EmailVerified,
			Name:          who.Name,
			Challenge:     started.Challenge,
			Intent:        started.Intent,
		})
		if err != nil {
			h.land(c, name, "", err)
			return
		}
		code := rand.Text()
		if err := h.store.Put(ctx, codeKey(code), vouched, SignInCodeTTL); err != nil {
			h.land(c, name, "", err)
			return
		}
		h.land(c, name, code, nil)
	}
}

// land sends the browser to the frontend, with the code of a sign-in or
// the code of the error that ended it. Both go in the fragment, which a
// browser sends to no server and no Referer header carries.
func (h *ProviderHandler) land(c *gin.Context, provider, code string, err error) {
	result := url.Values{"provider": {provider}}
	if err != nil {
		failure := apperr.From(err)
		// Nothing else reports it: the response is a redirect. The cause
		// of a sign-in that did not verify (a signature, a nonce, a state)
		// is what tells an attack from a mistake.
		level := slog.LevelWarn
		if failure.Kind() == apperr.KindInternal || failure.Kind() == apperr.KindUnavailable {
			level = slog.LevelError
		}
		h.logger.Log(c.Request.Context(), level, "sign-in at a provider did not complete",
			slog.String("provider", provider),
			slog.String("code", failure.Code()),
			slog.Any("error", err),
		)
		result.Set("error", failure.Code())
	} else {
		result.Set("code", code)
	}

	noStore(c)
	c.Redirect(http.StatusFound, h.landing+"#"+result.Encode())
}

// cookieName is the name of the sign-in cookie where this API is served.
func (h *ProviderHandler) cookieName() string {
	if h.secureCookie {
		return secureCookiePrefix + signInCookie
	}
	return signInCookie
}

func (h *ProviderHandler) setCookie(c *gin.Context, value string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{ //nolint:gosec // G124: Secure is off only where the API itself is served over http, on a developer's machine
		Name:     h.cookieName(),
		Value:    value,
		Path:     providersPath,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   h.secureCookie,
		// Lax: the provider sends the browser back with a top-level GET,
		// which carries it, and no request another site makes does.
		SameSite: http.SameSiteLaxMode,
	})
}

// noStore keeps a redirect that carries a secret out of every cache.
func noStore(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
}

// SignInCodeInput is the input that trades the code of a sign-in.
type SignInCodeInput struct {
	Body struct {
		Code     string `json:"code" minLength:"1" maxLength:"128" doc:"The code the sign-in at the provider ended with, from the fragment of the URL the browser landed on"`
		Verifier string `json:"verifier" minLength:"43" maxLength:"128" doc:"The secret whose SHA-256 the sign-in was started with, as its challenge"`
	}
}

// vouched reads who a code stands for, once, for the page that started the
// sign-in and for what it started it for. Anything else is
// ErrInvalidSignInCode, and the code is spent.
func (h *ProviderHandler) vouched(ctx context.Context, code, verifier, intent string) (oidc.Identity, error) {
	stored, found, err := h.store.Take(ctx, codeKey(code))
	if err != nil {
		return oidc.Identity{}, err
	}
	var who vouchedSignIn
	if !found || json.Unmarshal(stored, &who) != nil || who.Intent != intent || !answers(verifier, who.Challenge) {
		return oidc.Identity{}, ErrInvalidSignInCode
	}
	return oidc.Identity{
		Provider:      who.Provider,
		Subject:       who.Subject,
		Email:         who.Email,
		EmailVerified: who.EmailVerified,
		Name:          who.Name,
	}, nil
}

// Exchange trades the code of a sign-in for a session:
// POST /v1/auth/providers/exchange
func (h *ProviderHandler) Exchange(ctx context.Context, in *SignInCodeInput) (*Session, error) {
	who, err := h.vouched(ctx, in.Body.Code, in.Body.Verifier, IntentSignIn)
	if err != nil {
		return nil, err
	}
	return h.service.SignInWith(fromClient(ctx), who)
}

// Link trades the code of a sign-in for a link between the provider
// account and the signed-in account:
// POST /v1/auth/providers/link
//
// The code says which provider account, the session says which user, and
// the verifier says that this page started the sign-in, to link: a code
// someone else's sign-in ended with links nothing here.
func (h *ProviderHandler) Link(ctx context.Context, in *SignInCodeInput) (*api.Empty, error) {
	caller, userID, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	who, err := h.vouched(ctx, in.Body.Code, in.Body.Verifier, IntentLink)
	if err != nil {
		return nil, err
	}
	return nil, h.service.LinkIdentity(ctx, userID, caller.Session, who)
}
