package account

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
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
	// routes of this file and no other.
	signInCookie  = "signin_flow"
	providersPath = "/v1/auth/providers"

	// ProviderParam is the path parameter that names the provider.
	ProviderParam = "provider"
)

// OneTimeStore keeps a value until it is read, once. The redis battery's
// OneTime is one every replica shares; auth.NewMemoryTicketStore is one
// for a single replica.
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
	Provider string    `json:"provider"`
	Flow     oidc.Flow `json:"flow"`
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
// GET /v1/auth/providers/{provider}/start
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
		redirect, flow, err := provider.Begin(ctx)
		if err != nil {
			h.land(c, name, "", err)
			return
		}

		stored, err := json.Marshal(signIn{Provider: name, Flow: flow})
		if err != nil {
			h.land(c, name, "", err)
			return
		}
		// The cookie is what makes the sign-in this browser's: the flow is
		// kept under it, and a callback without it finds nothing. Without
		// that, someone could start a sign-in, sign in as themselves, and
		// have a victim's browser finish it into the attacker's account.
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
		cookie, err := c.Cookie(signInCookie)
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
		if !found || json.Unmarshal(stored, &started) != nil || started.Provider != name {
			h.land(c, name, "", oidc.ErrInvalidCallback)
			return
		}

		who, err := provider.Finish(ctx, started.Flow, c.Request.URL.Query())
		if err != nil {
			h.land(c, name, "", err)
			return
		}

		// Who signed in waits under a code, for the minute the frontend
		// needs to come and say what it is for.
		vouched, err := json.Marshal(who)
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
		if failure.Kind() == apperr.KindInternal || failure.Kind() == apperr.KindUnavailable {
			// Nothing else reports it: the response is a redirect.
			h.logger.ErrorContext(c.Request.Context(), "sign-in at a provider failed",
				slog.String("provider", provider),
				slog.Any("error", err),
			)
		}
		result.Set("error", failure.Code())
	} else {
		result.Set("code", code)
	}

	noStore(c)
	c.Redirect(http.StatusFound, h.landing+"#"+result.Encode())
}

func (h *ProviderHandler) setCookie(c *gin.Context, value string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{ //nolint:gosec // G124: Secure is off only where the API itself is served over http, on a developer's machine
		Name:     signInCookie,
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
		Code string `json:"code" minLength:"1" maxLength:"128" doc:"The code the sign-in at the provider ended with, from the fragment of the URL the browser landed on"`
	}
}

// vouched reads who a code stands for, once.
func (h *ProviderHandler) vouched(ctx context.Context, code string) (oidc.Identity, error) {
	stored, found, err := h.store.Take(ctx, codeKey(code))
	if err != nil {
		return oidc.Identity{}, err
	}
	var who oidc.Identity
	if !found || json.Unmarshal(stored, &who) != nil {
		return oidc.Identity{}, ErrInvalidSignInCode
	}
	return who, nil
}

// Exchange trades the code of a sign-in for a session:
// POST /v1/auth/providers/exchange
func (h *ProviderHandler) Exchange(ctx context.Context, in *SignInCodeInput) (*Session, error) {
	who, err := h.vouched(ctx, in.Body.Code)
	if err != nil {
		return nil, err
	}
	return h.service.SignInWith(fromClient(ctx), who)
}

// Link trades the code of a sign-in for a link between the provider
// account and the signed-in account:
// POST /v1/auth/providers/link
//
// The code says which provider account, the session says which user: a
// sign-in someone was tricked into finishing links nothing, since the
// browser that lands with the code is not signed in as whoever started it.
func (h *ProviderHandler) Link(ctx context.Context, in *SignInCodeInput) (*api.Empty, error) {
	_, userID, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	who, err := h.vouched(ctx, in.Body.Code)
	if err != nil {
		return nil, err
	}
	return nil, h.service.LinkIdentity(ctx, userID, who)
}
