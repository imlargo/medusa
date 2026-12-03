package bootstrap

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/api"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/auth/password"
	"github.com/imlargo/medusa/middleware"
	"github.com/imlargo/medusa/tracing"
	"github.com/imlargo/medusa/ws"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/device"
	"github.com/imlargo/medusa/app/internal/events"
	"github.com/imlargo/medusa/app/internal/hosturl"
	"github.com/imlargo/medusa/app/internal/org"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/user"
)

// apiVersion is the version of the contract in the OpenAPI document.
const apiVersion = "1.0.0"

// apiGroups are the groups every feature registers routes into, by who may
// call them. Each already carries the shared middleware stack, and every route
// registered on them is in the OpenAPI document.
type apiGroups struct {
	// public needs no credentials.
	public *api.Group
	// protected requires a valid JWT access token, and says so in the
	// document.
	protected *api.Group
	// verified is protected, and also requires the account's email address
	// to be verified: it answers 403 account.email_not_verified otherwise.
	verified *api.Group
	// sensitive is protected, for the routes whose body carries a password.
	// It does not run the idempotency middleware, which keeps a hash of the
	// body of every request sent with a key: a plain hash of a password
	// would sit in a table for a day.
	sensitive *api.Group
	// tenant is protected, for the routes that act in an organization: the
	// one their path names as {organization_id}. It answers 404
	// org.not_found to a caller who is not a member of it, and gives the
	// others that organization as the tenant of their principal, and the
	// permissions of their role in it.
	tenant *api.Group
}

// requireVerifiedEmail lets a request through only if the signed-in account
// has verified its address. It is checked on every request, not read from
// the token: an address verified a second ago counts, with the same token.
func requireVerifiedEmail(accounts *account.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := auth.SubjectFrom[int64](c.Request.Context())
		if !ok {
			medusa.AbortWithError(c, medusa.ErrMissingCredentials)
			return
		}
		err := accounts.RequireVerifiedEmail(c.Request.Context(), userID)
		if errors.Is(err, user.ErrNotFound) {
			// The token is of an account that was deleted since it was
			// signed: it is nobody's now.
			err = auth.ErrInvalidToken.WithCause(err)
		}
		if err != nil {
			medusa.AbortWithError(c, err)
			return
		}
		c.Next()
	}
}

// newRouter builds the Gin engine: router mode, global middleware and routes.
func newRouter(c *Container) *gin.Engine {
	router, _ := newRouterAndContract(c)
	return router
}

// newRouterAndContract is newRouter, and the contract the routes were
// registered on: its OpenAPI document.
func newRouterAndContract(c *Container) (*gin.Engine, *api.API) {
	gin.SetMode(ginMode(c))

	router := gin.New()

	// Gin trusts every proxy by default, which makes gin.ClientIP return the
	// leftmost X-Forwarded-For entry: a value the caller chose. Anything keyed
	// on it - access logs, metrics labels, an audit trail - is then attacker
	// controlled. Declaring the proxies fixes that; declaring none makes
	// ClientIP report the address that actually opened the connection, which is
	// the right answer when nothing sits in front of this server.
	//
	// The rate limiter does not rely on this: it derives its own address from
	// the same configuration and refuses to start if asked to read a forwarding
	// header without being told which hops to believe. This is for everything
	// else.
	if err := router.SetTrustedProxies(c.Config.RateLimiter.TrustedProxies); err != nil {
		// Unreachable: the CIDR blocks are validated when the configuration is
		// loaded. Log rather than ignore, so a future change cannot make this
		// silent.
		c.Logger.Error("invalid trusted proxy configuration", slog.Any("error", err))
	}

	// Tracing first, so everything a request does is inside its span, and the
	// access log line carries the trace.
	router.Use(tracing.Middleware(c.serviceName), accessLogMiddleware(c.Logger))

	return router, registerRoutes(router, c)
}

// jwksPath is where the public keys of the access tokens are served.
const jwksPath = "/.well-known/jwks.json"

// mailPreviewPath is where the mail templates are previewed in development.
const mailPreviewPath = "/dev/mail"

// ginMode maps the deployment environment onto Gin's own mode. Release mode
// disables Gin's debug output and startup warnings.
func ginMode(c *Container) string {
	if c.Config.Environment.IsProduction() {
		return gin.ReleaseMode
	}
	return gin.DebugMode
}

// registerRoutes installs the global middleware and every route of the API,
// and returns the contract they are in.
//
// Middleware order matters: the request ID comes first so everything downstream
// can log it, CORS runs before any middleware that may abort so preflight
// responses keep their headers, and metrics wrap the rest to measure the real
// end-to-end latency of a request. Recover comes last, so a panic still
// reaches the access log and the metrics as a 500.
func registerRoutes(router *gin.Engine, c *Container) *api.API {
	router.Use(
		middleware.RequestID(),
		middleware.SecureHeaders(),
		middleware.CORS(allowedOrigins(c)),
		middleware.BodyLimit(c.Config.Runtime.MaxRequestBody),
	)
	if c.Metrics != nil {
		router.Use(middleware.Metrics(c.Metrics))
	}
	router.Use(
		middleware.Recover(c.Logger),
		middleware.Timeout(c.Config.Runtime.RequestTimeout),
	)

	if c.Metrics != nil && c.Config.Server.AdminPort == 0 {
		// Scraped from this container's own registry, not the global default.
		// It exposes internal request paths and latencies, so restrict it at the
		// ingress or network layer, or set ADMIN_PORT: the admin listener
		// then serves it and this port does not (see newAdmin).
		router.GET("/metrics", gin.WrapH(promhttp.HandlerFor(c.MetricsRegistry, promhttp.HandlerOpts{})))
	}

	// The contract: every typed route below is in its OpenAPI document. The
	// document and its page are served only when docs are enabled, which is
	// off by default in production: publishing the whole API surface,
	// including routes not yet meant to be public, should be a decision.
	contract := api.New(router, "Medusa example API", apiVersion,
		api.WithDescription("Accounts, sessions and a per-user event stream, built on Medusa."),
		api.WithBearerAuth(),
		api.WithDocs(c.Config.Runtime.DocsEnabled),
	)

	// Probes sit outside the API group on purpose: no auth and no rate limit, so
	// orchestrators keep getting an answer even while the app sheds load.
	router.GET("/health", c.Handlers.Health.Live)
	router.GET("/ready", c.Handlers.Health.Ready)

	// The public keys of the access tokens, for a service that verifies
	// them without holding a key that signs (auth.NewVerifier). Empty while
	// the tokens are signed with JWT_SECRET.
	router.GET(jwksPath, gin.WrapH(c.JWT.JWKS()))

	// Every mail the app sends, rendered with its sample. It shows no data
	// of anyone, and is still for whoever writes the templates: development
	// only.
	if c.Config.Environment.IsDevelopment() && c.MailTemplates != nil {
		router.GET(mailPreviewPath, gin.WrapH(c.MailTemplates.Preview()))
	}

	v1 := router.Group("/v1")

	// Rate limiting covers public endpoints too: unauthenticated login and
	// register calls are precisely what needs throttling.
	if c.RateLimiter != nil {
		v1.Use(middleware.RateLimit(c.RateLimiter))
	}

	// After the authentication, so a key belongs to the user who sent it.
	// The verified group checks the address before the idempotency store,
	// so a key is not spent on a request that is refused.
	// So does the tenant group with the membership: a stored answer is
	// replayed only to someone who is still a member. A client that repeats
	// a request that took it out of the organization (a leave, a delete)
	// gets 404 and not its first answer.
	guards := []gin.HandlerFunc{auth.Middleware(c.JWT)}
	verifiedGuards := []gin.HandlerFunc{auth.Middleware(c.JWT), c.Handlers.RequireVerifiedEmail}
	tenantGuards := []gin.HandlerFunc{auth.Middleware(c.JWT), auth.Enrich(c.Handlers.Org.Enter)}
	if c.Idempotency != nil {
		idempotent := middleware.Idempotency(c.Idempotency, idempotencyCaller)
		guards = append(guards, idempotent)
		verifiedGuards = append(verifiedGuards, idempotent)
		tenantGuards = append(tenantGuards, idempotent)
	}

	groups := apiGroups{
		public: contract.Group(v1),
		// The middleware that guards the group and the scheme the document
		// shows for it are one declaration.
		protected: contract.Group(v1, api.Secured(api.BearerAuth, guards...)),
		verified:  contract.Group(v1, api.Secured(api.BearerAuth, verifiedGuards...)),
		sensitive: contract.Group(v1, api.Secured(api.BearerAuth, auth.Middleware(c.JWT))),
		tenant:    contract.Group(v1, api.Secured(api.BearerAuth, tenantGuards...)),
	}

	registerAccountRoutes(groups, c)
	registerProviderRoutes(groups, c)
	registerEventRoutes(groups, c)
	registerDeviceRoutes(groups, c)
	registerOrgRoutes(groups, c)
	registerInvitationRoutes(groups, c)

	return contract
}

// idempotencyCaller scopes an Idempotency-Key to the signed-in user: two users
// that send the same key never see each other's answer.
func idempotencyCaller(r *http.Request) string {
	caller, _ := auth.PrincipalFrom(r.Context())
	return caller.Subject
}

// allowedOrigins is the configured CORS origins plus the server's own URL,
// which is always allowed.
func allowedOrigins(c *Container) []string {
	origins := make([]string, 0, len(c.Config.CORS.AllowedOrigins)+1)
	origins = append(origins, c.Config.CORS.AllowedOrigins...)
	return append(origins, hosturl.Complete(c.Config.Server.Host))
}

func registerAccountRoutes(g apiGroups, c *Container) {
	h := c.Handlers.Account

	api.Post(g.public, "/auth/register", h.Register,
		api.Summary("Create an account"),
		api.Description("Creates an account and signs it in."),
		api.Status(http.StatusCreated),
		api.Errors(user.ErrEmailTaken, password.ErrTooShort, password.ErrTooLong),
	)
	api.Post(g.public, "/auth/login", h.Login,
		api.Summary("Sign in"),
		api.Description("Signs in with an email and a password. After several failed sign-ins in a row an account waits before the next one, and a sign-in made during the wait is answered like a wrong password. Send the device_token of the device's last session for the account: a sign-in with it waits only for the failures of this device, not for those of anyone else who tries the account."),
		api.Errors(account.ErrInvalidCredentials),
	)
	// Public on purpose: the refresh token is the credential of both.
	api.Post(g.public, "/auth/refresh", h.Refresh,
		api.Summary("Refresh the session"),
		api.Description("Trades a refresh token for a new access token and a new refresh token. The old refresh token stops working; using it again ends the session."),
		api.Errors(auth.ErrInvalidRefreshToken),
	)
	api.Post(g.public, "/auth/logout", h.Logout,
		api.Summary("Sign out"),
		api.Description("Ends the session of a refresh token, on every device that holds a token of it. Signing out twice is not an error."),
	)
	// Public: whoever forgot the password cannot sign in. Both are under the
	// auth rate limit, per client address; a reset is also mailed at most
	// once every five minutes per address it is asked for.
	api.Post(g.public, "/auth/password/forgot", h.ForgotPassword,
		api.Summary("Ask for a password reset"),
		api.Description("Mails a link that resets the password, if the email is the one of an account. The answer is the same whether it is or not. A new link voids the one before, and an address is mailed at most one every five minutes."),
	)
	api.Post(g.public, "/auth/password/reset", h.ResetPassword,
		api.Summary("Reset the password"),
		api.Description("Sets a new password with the token of the link that was mailed, and signs the account out on every device. The address of the account is verified by it. The token works once."),
		api.Errors(auth.ErrInvalidOneTimeToken, password.ErrTooShort, password.ErrTooLong),
	)
	api.Get(g.protected, "/auth/sessions", h.Sessions,
		api.Summary("The signed-in user's sessions"),
		api.Description("Every sign-in that can still get new tokens, the most recently used first. The one this request comes from is marked."),
		api.Errors(auth.ErrInvalidToken),
	)
	api.Delete(g.protected, "/auth/sessions/{id}", h.EndSession,
		api.Summary("Sign one session out"),
		api.Description("The session gets no new tokens. Its access token works until it expires."),
		api.Errors(auth.ErrInvalidToken, session.ErrNotFound),
	)
	api.Delete(g.protected, "/auth/sessions", h.EndOtherSessions,
		api.Summary("Sign every other session out"),
		api.Description("Ends every session of the user but the one this request comes from."),
		api.Errors(auth.ErrInvalidToken, account.ErrCurrentSessionUnknown),
	)

	// Not public: the token says the mailbox was read, the session says by
	// whoever knows the account's password. The link alone would let the
	// owner of a mailbox verify an account someone else registered with it.
	api.Post(g.protected, "/auth/email/verify", h.VerifyEmail,
		api.Summary("Verify the email address"),
		api.Description("Verifies the address of the signed-in account with the token of the link mailed to it. The token works once, and only for the account it was mailed for."),
		api.Errors(auth.ErrInvalidToken, auth.ErrInvalidOneTimeToken),
	)
	api.Post(g.protected, "/auth/email/verification", h.ResendVerification,
		api.Summary("Send the verification link again"),
		api.Description("Mails a new link to the signed-in account's address, which voids the one before. At most one every five minutes; nothing is sent to an address that is already verified."),
		api.Errors(auth.ErrInvalidToken),
	)

	api.Post(g.sensitive, "/auth/password/change", h.ChangePassword,
		api.Summary("Change the password"),
		api.Description("Replaces the password of the signed-in account, which has to send the current one, and signs it out on every other device. The owner is told by mail. Do not send an Idempotency-Key."),
		api.Errors(auth.ErrInvalidToken, account.ErrWrongPassword, account.ErrCurrentSessionUnknown, account.ErrIdempotencyKeyWithPassword, password.ErrTooShort, password.ErrTooLong, user.ErrNotFound),
	)
	api.Post(g.sensitive, "/auth/email/change", h.ChangeEmail,
		api.Summary("Ask to change the email address"),
		api.Description("Mails a link to the new address. The account keeps its address until the link is followed. Asking again replaces the address that was waiting and voids its link; an account can ask once every five minutes. Do not send an Idempotency-Key."),
		api.Errors(auth.ErrInvalidToken, account.ErrWrongPassword, account.ErrEmailChangeTooSoon, account.ErrIdempotencyKeyWithPassword, user.ErrEmailTaken, user.ErrNotFound),
	)
	// Not public, like the verification: the token says which address,
	// the session says which account. Someone who only reads the new
	// mailbox changes nothing.
	api.Post(g.protected, "/auth/email/change/confirm", h.ConfirmEmailChange,
		api.Summary("Confirm the new email address"),
		api.Description("Gives the signed-in account the address the link was mailed to, verified, with the token of the link. The old address is told by mail. The token works once, and only while the account still waits on that address."),
		api.Errors(auth.ErrInvalidToken, auth.ErrInvalidOneTimeToken, user.ErrEmailTaken, user.ErrNotFound),
	)

	api.Get(g.protected, "/auth/user", h.Me,
		api.Summary("The signed-in user"),
		api.Errors(auth.ErrInvalidToken, user.ErrNotFound),
	)
}

// registerProviderRoutes registers the sign-in at identity providers. The
// routes are there whichever providers are configured: one that is not
// answers account.provider_unknown.
func registerProviderRoutes(g apiGroups, c *Container) {
	h := c.Handlers.Providers

	// Pages a browser navigates to, not calls: plain Gin handlers that
	// always answer with a redirect. Document lists them.
	start := "/auth/providers/:" + account.ProviderParam + "/start"
	callback := "/auth/providers/:" + account.ProviderParam + "/callback"
	g.public.Router().GET(start, h.Start())
	g.public.Router().GET(callback, h.Callback())

	api.Document(g.public, http.MethodGet, "/auth/providers/{"+account.ProviderParam+"}/start",
		api.Summary("Sign in at an identity provider"),
		api.Description("Send the browser here, as a navigation and not as a call, with ?challenge= and optionally &intent=link: it is redirected to the provider (google, microsoft or github) to sign in. The challenge is the SHA-256, in base64url without padding, of a random verifier of 43 to 128 characters that the page keeps, for example in sessionStorage. The browser ends on the frontend's /auth/callback, with provider and code in the URL's fragment, or provider and error when the sign-in did not complete. The error is the code of a problem: oidc.sign_in_refused when the user declined, oidc.invalid_callback or oidc.sign_in_failed when the sign-in has to be started again, oidc.provider_unavailable, account.provider_unknown, account.invalid_sign_in_start or server.internal. Trade the code and the verifier with POST /v1/auth/providers/exchange to sign in, or, when the sign-in was started with intent=link, with POST /v1/auth/providers/link. A page that lands with a code and holds no verifier did not start the sign-in: it must drop the code. Either way the page removes the fragment from the URL at once (history.replaceState), before anything else can read the address."),
		api.Status(http.StatusFound),
	)
	api.Document(g.public, http.MethodGet, "/auth/providers/{"+account.ProviderParam+"}/callback",
		api.Summary("Where the provider sends the browser back"),
		api.Description("The redirect URL to register at the provider. No client calls it."),
		api.Status(http.StatusFound),
	)

	// Under the auth rate limit, like every POST under /v1/auth.
	api.Post(g.public, "/auth/providers/exchange", h.Exchange,
		api.Summary("Sign in with the code of a provider sign-in"),
		api.Description("Trades the code the browser landed with, and the verifier the sign-in was started with, for a session. The code works once and for a minute. A provider account that is not linked signs in by its email, when the provider verified it: to the account with that address if its own address is verified, or to a new account. Otherwise sign in with the password and link the provider."),
		api.Errors(account.ErrInvalidSignInCode, account.ErrProviderEmailUnverified, account.ErrProviderNotLinked, account.ErrProviderAccountTaken, account.ErrProviderAlreadyLinked),
	)
	// Only an account whose address is verified: one that is not may have
	// been registered by someone else, and the link would outlive the
	// password its owner resets.
	api.Post(g.verified, "/auth/providers/link", h.Link,
		api.Summary("Link a provider to the signed-in account"),
		api.Description("Trades the code the browser landed with, and the verifier a sign-in started with intent=link, for a link: from then on, signing in at the provider with that account signs in to this one. Linking it again changes nothing. The account's own address has to be verified, and its session has to be one that has not ended. The owner is told by mail. A password reset removes the links of the account."),
		api.Errors(auth.ErrInvalidToken, account.ErrEmailNotVerified, account.ErrCurrentSessionUnknown, account.ErrInvalidSignInCode, account.ErrProviderAccountTaken, account.ErrProviderAlreadyLinked, user.ErrNotFound),
	)
}

func registerEventRoutes(g apiGroups, c *Container) {
	h := c.Handlers.Events

	// The stream is a plain Gin handler: it never finishes, and it
	// authenticates itself, because it takes a ticket as well as the access
	// token and ends when the credential does. Hence public here, not
	// unauthenticated. Document lists it.
	g.public.Router().GET("/events", h.Stream())
	api.Document(g.public, http.MethodGet, "/events",
		api.Summary("Stream of the signed-in user's events"),
		api.Description("Server-sent events. Send the access token as a Bearer header, or, where headers cannot be set (a browser's EventSource), a ticket from POST /v1/events/ticket as the ticket query parameter. A ticket opens one stream: to reconnect, get a new ticket and send the id of the last event received as the last_event_id query parameter. An access token in the URL is not accepted."),
		api.Errors(medusa.ErrMissingCredentials, medusa.ErrMalformedCredentials, auth.ErrInvalidToken, auth.ErrInvalidTicket),
	)

	api.Post(g.protected, "/events/ticket", h.Ticket,
		api.Summary("Get a ticket that opens one stream"),
		api.Description("For clients that cannot send the Authorization header when they open the stream. The ticket works once and for a few seconds. Do not send an Idempotency-Key: every request gets a new ticket."),
		api.Status(http.StatusCreated),
		api.Errors(auth.ErrInvalidToken, events.ErrUsersOnly, events.ErrTicketWithIdempotencyKey),
	)

	// Writing is for accounts that verified their address.
	api.Post(g.verified, "/events/publish", h.Publish,
		api.Summary("Publish an event to your own stream"),
		api.Description("Only for an account whose email address is verified."),
		api.Status(http.StatusCreated),
		api.Errors(auth.ErrInvalidToken, account.ErrEmailNotVerified, events.ErrPublishFailed),
		// A client that timed out can send the same key again and not
		// publish the event twice.
		api.Idempotent(),
	)
}

// Template for adding a new feature:
//
//	func registerProductRoutes(g apiGroups, c *Container) {
//	    h := c.Handlers.Product
//	    api.Get(g.protected, "/products", h.List)
//	    api.Get(g.protected, "/products/{id}", h.Get, api.Errors(product.ErrNotFound))
//	    api.Post(g.protected, "/products", h.Create, api.Status(http.StatusCreated))
//	    api.Patch(g.protected, "/products/{id}", h.Update, api.Errors(product.ErrNotFound))
//	    api.Delete(g.protected, "/products/{id}", h.Delete, api.Errors(product.ErrNotFound))
//	}

func registerOrgRoutes(g apiGroups, c *Container) {
	h := c.Handlers.Org

	// Not in an organization yet: these two are how a user gets to one.
	api.Post(g.protected, "/organizations", h.Create,
		api.Summary("Create an organization"),
		api.Description("The caller becomes its owner."),
		api.Status(http.StatusCreated),
		api.Idempotent(),
		api.Errors(auth.ErrInvalidToken, org.ErrNameRequired),
	)
	api.Get(g.protected, "/organizations", h.List,
		api.Summary("List the caller's organizations"),
		api.Description("Every organization the caller is a member of, with the role in each. A request acts in the organization its path names: a client switches by calling the routes of another one."),
		api.Errors(auth.ErrInvalidToken, api.ErrInvalidCursor),
	)

	const one = "/organizations/{" + org.PathParam + "}"
	api.Get(g.tenant, one, h.Get,
		api.Summary("Get an organization"),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound),
	)
	api.Patch(g.tenant, one, h.Rename,
		api.Summary("Rename an organization"),
		api.Permissions(auth.RequirePermission, org.PermissionWrite),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound, org.ErrNameRequired, auth.ErrPermissionDenied),
	)
	api.Delete(g.tenant, one, h.Delete,
		api.Summary("Delete an organization"),
		api.Description("Its memberships go with it. Only an owner may."),
		api.Permissions(auth.RequirePermission, org.PermissionDelete),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound, auth.ErrPermissionDenied),
	)
	api.Post(g.tenant, one+"/leave", h.Leave,
		api.Summary("Leave an organization"),
		api.Description("Ends the caller's own membership. The only owner makes another member an owner first, or deletes the organization."),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound, org.ErrLastOwner),
	)

	api.Get(g.tenant, one+"/members", h.Members,
		api.Summary("List the members of an organization"),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound, api.ErrInvalidCursor),
	)
	api.Patch(g.tenant, one+"/members/{user_id}", h.SetRole,
		api.Summary("Change the role of a member"),
		api.Description("An admin manages members and admins. Only an owner makes an owner, or changes one."),
		api.Permissions(auth.RequirePermission, org.PermissionWriteMembers),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound, org.ErrMemberNotFound, org.ErrRoleNotAllowed, org.ErrLastOwner, auth.ErrPermissionDenied),
	)
	api.Delete(g.tenant, one+"/members/{user_id}", h.RemoveMember,
		api.Summary("Remove a member"),
		api.Permissions(auth.RequirePermission, org.PermissionWriteMembers),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound, org.ErrMemberNotFound, org.ErrRoleNotAllowed, org.ErrLastOwner, auth.ErrPermissionDenied),
	)
}

func registerInvitationRoutes(g apiGroups, c *Container) {
	h := c.Handlers.Org

	const invitations = "/organizations/{" + org.PathParam + "}/invitations"
	api.Post(g.tenant, invitations, h.Invite,
		api.Summary("Invite an address to an organization"),
		api.Description("Mails the address a link that accepts or declines, which works for seven days. Inviting an address again replaces its invitation, and the link mailed before stops working. Nobody invites to a role above their own."),
		api.Status(http.StatusCreated),
		api.Permissions(auth.RequirePermission, org.PermissionWriteMembers),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound, org.ErrRoleNotAllowed, org.ErrAlreadyMember, org.ErrTooManyInvitations, auth.ErrPermissionDenied),
	)
	api.Get(g.tenant, invitations, h.Invitations,
		api.Summary("List the invitations of an organization that wait"),
		api.Permissions(auth.RequirePermission, org.PermissionWriteMembers),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound, api.ErrInvalidCursor, auth.ErrPermissionDenied),
	)
	api.Delete(g.tenant, invitations+"/{invitation_id}", h.Revoke,
		api.Summary("Revoke an invitation"),
		api.Description("Its link stops working."),
		api.Permissions(auth.RequirePermission, org.PermissionWriteMembers),
		api.Errors(auth.ErrInvalidToken, org.ErrNotFound, org.ErrInvitationNotFound, auth.ErrPermissionDenied),
	)

	// The answers are outside any organization: the token names it.
	api.Post(g.protected, "/invitations/accept", h.Accept,
		api.Summary("Accept an invitation"),
		api.Description("Makes the caller a member of the organization that invited their address, with the token of the link mailed to it. The caller's account has that address: someone invited before they had an account creates one with it first. An account with another address is refused, and so is one that has not verified the address: the link keeps working after both."),
		api.Errors(auth.ErrInvalidToken, auth.ErrInvalidOneTimeToken, org.ErrInvitationForAnotherAddress, org.ErrAddressNotVerified, org.ErrAlreadyMember),
	)
	// Public: whoever has the link may say no, with or without an account.
	api.Post(g.public, "/invitations/decline", h.Decline,
		api.Summary("Decline an invitation"),
		api.Description("With the token of the link mailed with the invitation. It needs no account."),
		api.Errors(auth.ErrInvalidOneTimeToken),
	)
}

func registerDeviceRoutes(g apiGroups, c *Container) {
	h := c.Handlers.Device

	// The socket is a plain Gin handler: it is upgraded, not answered, and
	// its only credential is the ticket in its URL, which it checks before
	// the upgrade. Hence public here, not unauthenticated. Document lists
	// it.
	g.public.Router().GET("/device/socket", h.Socket())
	api.Document(g.public, http.MethodGet, "/device/socket",
		api.Summary("The socket of the signed-in user's device"),
		api.Description("A websocket. Open it with a ticket from POST /v1/device/ticket as the ticket query parameter. The API sends commands as JSON text messages, {\"id\", \"command\", \"args\"}, and the device answers each with {\"id\", \"result\"} carrying the same id. A user has one device connected: opening another socket closes the one before with the status 4000, after which that device does not reconnect. A socket is closed with 4001 once it has been open for the lifetime of an access token, and with 1012 or 1013 when its server restarts: in each case the device gets a new ticket and opens it again."),
		api.Status(http.StatusSwitchingProtocols),
		api.Errors(medusa.ErrMissingCredentials, auth.ErrInvalidTicket, ws.ErrDraining),
	)

	api.Post(g.protected, "/device/ticket", h.Ticket,
		api.Summary("Get a ticket that opens one socket"),
		api.Description("The ticket works once and for a few seconds. Do not send an Idempotency-Key: every request gets a new ticket."),
		api.Status(http.StatusCreated),
		api.Errors(auth.ErrInvalidToken, device.ErrUsersOnly, device.ErrTicketWithIdempotencyKey),
	)

	api.Get(g.protected, "/device", h.Status,
		api.Summary("Whether your device is connected"),
		api.Errors(auth.ErrInvalidToken, ws.ErrUnavailable),
	)

	api.Post(g.protected, "/device/commands", h.Command,
		api.Summary("Send a command to your device"),
		api.Description("Sends the command to the device's socket, on whichever replica holds it, and answers with the device's reply. A device that does not reply within five seconds answers 503, after which the command may still have run."),
		api.Errors(auth.ErrInvalidToken, ws.ErrNotConnected, ws.ErrNoReply, ws.ErrUnavailable, device.ErrInvalidReply),
	)
}
