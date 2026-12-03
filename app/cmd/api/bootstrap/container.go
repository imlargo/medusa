package bootstrap

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/imlargo/ratelimit"
	ratelimitredis "github.com/imlargo/ratelimit/backends/redis"
	ratelimitprom "github.com/imlargo/ratelimit/metrics/prometheus"
	"github.com/imlargo/sse"
	"github.com/imlargo/sse/logs/redislog"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	goredis "github.com/redis/go-redis/v9"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/auth/oidc"
	"github.com/imlargo/medusa/health"
	"github.com/imlargo/medusa/mail"
	"github.com/imlargo/medusa/metrics"
	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/backplane"
	"github.com/imlargo/medusa/postgres/idempotency"
	"github.com/imlargo/medusa/postgres/onetime"
	"github.com/imlargo/medusa/redis"
	"github.com/imlargo/medusa/storage"
	"github.com/imlargo/medusa/tracing"
	"github.com/imlargo/medusa/ws"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/config"
	"github.com/imlargo/medusa/app/internal/device"
	"github.com/imlargo/medusa/app/internal/events"
	"github.com/imlargo/medusa/app/internal/identity"
	"github.com/imlargo/medusa/app/internal/mails"
	"github.com/imlargo/medusa/app/internal/org"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/throttle"
	"github.com/imlargo/medusa/app/internal/token"
	"github.com/imlargo/medusa/app/internal/user"
)

const (
	// healthCheckTimeout bounds how long the readiness endpoint waits for all
	// dependency checks combined before reporting the app as unhealthy.
	healthCheckTimeout = 5 * time.Second

	// redisKeyPrefix starts every key the app writes to Redis, so two
	// applications on one server never share rate limits or events.
	redisKeyPrefix = "medusa"

	// rateLimitKeyPrefix and eventLogKey are what the rate limiter and the
	// event log write under.
	rateLimitKeyPrefix = redisKeyPrefix + ":ratelimit"
	eventLogKey        = redisKeyPrefix + ":events"

	// eventRetention is how long a published event stays replayable, which is
	// the window a reconnecting client can resume from without losing events.
	eventRetention = 5 * time.Minute

	// userCachePrefix and userCacheTTL are where and for how long the
	// signed-in user of GET /v1/auth/user is cached. The time is also how long
	// a change the cache was not told about stays hidden.
	userCachePrefix = redisKeyPrefix + ":account.user"
	userCacheTTL    = 5 * time.Minute

	// streamTicketPrefix is where the tickets that open an event stream
	// are kept until they are used, and streamTicketPurpose what they are
	// issued for: a ticket for another kind of connection does not open
	// the stream.
	streamTicketPrefix  = redisKeyPrefix + ":events.tickets"
	streamTicketPurpose = "events.stream"

	// The same for the tickets that open a device's socket.
	socketTicketPrefix  = redisKeyPrefix + ":device.tickets"
	socketTicketPurpose = "device.socket"

	// socketPrefix is where the replicas keep which of them holds each
	// websocket, and the channels they reach each other on.
	socketPrefix = redisKeyPrefix + ":sockets"

	// socketBackplane names the same thing in Postgres, for a deployment
	// that set SOCKET_BACKPLANE=postgres.
	socketBackplane = "device.sockets"

	// signInPrefix is where the sign-ins at a provider are kept while they
	// are in progress, and the codes they end with until they are traded.
	signInPrefix = redisKeyPrefix + ":account.signin"

	// providerCallbackPath is where a provider sends the browser back,
	// under the API's public URL, and signInLandingPath the page of the
	// frontend the browser ends on.
	providerCallbackPath = "/v1/auth/providers/%s/callback"
	signInLandingPath    = "/auth/callback"
)

// Container holds every dependency of the application.
//
// Optional components are nil when the matching Options flag is off or the
// configuration for them is absent; always check before use.
type Container struct {
	Config *config.Config
	Logger *slog.Logger

	// Infrastructure, always present.
	DB    *pgxpool.Pool
	Store *store.Store
	JWT   *auth.JWT[int64]

	// Idempotency keeps the answers of requests sent with an Idempotency-Key.
	Idempotency *idempotency.Store

	// Mail sends through SMTP, or writes each message to the log when no
	// server is configured.
	Mail mail.Sender

	// MailTemplates renders the messages the app sends.
	MailTemplates *mail.Templates

	// Providers are the identity providers people can sign in at: the ones
	// that are configured, which may be none.
	Providers []*oidc.Provider

	// Infrastructure, optional.
	RedisClient *goredis.Client     // nil unless Redis is configured
	Storage     storage.FileStorage // nil unless object storage is configured
	Metrics     *metrics.HTTP       // nil unless metrics are enabled
	RateLimiter *ratelimit.Limiter  // nil unless rate limiting is enabled

	// Events publishes server-sent events. Always present: its log is in
	// Redis when Redis is configured and in memory otherwise.
	Events *sse.Broker

	// EventsLifecycle tracks open SSE sessions so they can be drained together
	// on shutdown. Without it they would be drained one connection at a time by
	// the HTTP server's timeout, which is to say not at all.
	EventsLifecycle *sse.Lifecycle

	// Sockets holds the websockets open on this replica. Always present:
	// with Redis the other replicas reach them, without it only this one.
	Sockets *ws.Hub

	HealthService *health.Service

	Services *Services
	Handlers *Handlers

	// MetricsRegistry is what the /metrics endpoint scrapes. nil when metrics
	// are disabled.
	MetricsRegistry *prometheus.Registry

	// serviceName is what the process is called in its traces.
	serviceName string

	// closers releases resources in reverse order of acquisition.
	closers []func() error
}

// Services holds the application services, one per feature that has one.
type Services struct {
	Account *account.Service
	Org     *org.Service
}

// Handlers holds the HTTP handlers, one per feature.
type Handlers struct {
	Health  *health.Handler
	Account *account.Handler
	Events  *events.Handler
	Device  *device.Handler
	Org     *org.Handler

	// Providers serves the sign-in at identity providers.
	Providers *account.ProviderHandler

	// RequireVerifiedEmail guards the routes that are only for accounts
	// whose address is verified.
	RequireVerifiedEmail gin.HandlerFunc
}

// Options selects which optional components to initialize. A component is only
// built when its flag is on and the corresponding configuration is present.
type Options struct {
	WithRedis   bool
	WithStorage bool
	WithMetrics bool
}

// DefaultOptions enables every optional component.
func DefaultOptions() Options {
	return Options{
		WithRedis:   true,
		WithStorage: true,
		WithMetrics: true,
	}
}

// MinimalOptions keeps only the database and JWT.
func MinimalOptions() Options {
	return Options{}
}

// newLogger is the process logger: JSON on stderr, info and above, with the
// request ID and the trace on every line logged with a request's context.
func newLogger() *slog.Logger {
	return slog.New(tracing.LogHandler(medusa.LogHandler(slog.NewJSONHandler(os.Stderr, nil))))
}

// tracingStopTimeout bounds sending the last spans when the process exits.
const tracingStopTimeout = 5 * time.Second

// StartTracing traces the process as serviceName. Spans go to the OTLP
// endpoint in OTEL_EXPORTER_OTLP_ENDPOINT; without one nothing is traced.
// The spans not yet sent are flushed when the container closes.
func (c *Container) StartTracing(ctx context.Context, serviceName string) error {
	shutdown, err := tracing.Setup(ctx, tracing.Config{ServiceName: serviceName})
	if err != nil {
		return err
	}
	c.serviceName = serviceName

	c.onClose(func() error {
		stopCtx, cancel := context.WithTimeout(context.Background(), tracingStopTimeout)
		defer cancel()
		return shutdown(stopCtx)
	})
	return nil
}

// NewContainer wires all dependencies. On failure it closes whatever was
// already opened, so the caller never has to clean up after an error.
//
// ctx bounds the connectivity checks performed while dialing dependencies.
func NewContainer(ctx context.Context, cfg *config.Config, opts Options) (*Container, error) {
	c := &Container{
		Config: cfg,
		Logger: newLogger(),
	}
	// For the code that is handed no logger and logs through the default,
	// such as postgres.AfterCommit.
	slog.SetDefault(c.Logger)

	if err := c.initInfrastructure(ctx, opts); err != nil {
		// The caller only gets the initialization error, so surface any
		// cleanup failure through the logger instead of swallowing it.
		if closeErr := c.Close(); closeErr != nil {
			c.Logger.Error("failed to release partially initialized resources", slog.Any("error", closeErr))
		}
		return nil, err
	}

	c.HealthService = c.buildHealthService()
	c.Services = c.buildServices()
	c.Handlers = c.buildHandlers()

	return c, nil
}

// initInfrastructure opens the external resources the app depends on.
func (c *Container) initInfrastructure(ctx context.Context, opts Options) error {
	cfg := c.Config

	db, err := postgres.Open(ctx, cfg.Database.URL, c.Logger,
		// Statement logging only outside production: it writes user data.
		postgres.WithQueryLogging(!cfg.Environment.IsProduction()),
		// A span per statement, inside the request or the job that ran it.
		postgres.WithQueryObserver(tracing.QueryObserver),
	)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	c.DB = db
	c.onClose(func() error {
		db.Close()
		return nil
	})

	c.Store = store.New(db)
	c.Idempotency = idempotency.New(db)

	if c.Mail, err = newMailSender(cfg.Mail, c.Logger); err != nil {
		return err
	}
	// Every template is rendered once here: one that cannot be would
	// otherwise be found by the first message that needs it.
	if c.MailTemplates, err = mails.Load(); err != nil {
		return err
	}

	jwtAuth, err := newJWT(cfg.Auth)
	if err != nil {
		return fmt.Errorf("initialize jwt: %w", err)
	}
	c.JWT = jwtAuth

	// Built, not called: a provider that is down fails the sign-ins made
	// through it, not the start of the API.
	if c.Providers, err = newSignInProviders(cfg.Providers); err != nil {
		return fmt.Errorf("initialize the sign-in providers: %w", err)
	}

	// Redis first: with it, the event log and the rate limiter below are
	// shared by every replica.
	if opts.WithRedis && cfg.Redis.Enabled() {
		redisClient, err := redis.Open(ctx, cfg.Redis.URL)
		if err != nil {
			return fmt.Errorf("connect to redis: %w", err)
		}
		c.RedisClient = redisClient
		c.onClose(redisClient.Close)
		c.Logger.Info("redis initialized")
	}

	eventLog, err := newEventLog(ctx, c.RedisClient, eventLogKey, c.Logger)
	if err != nil {
		return fmt.Errorf("initialize the event log: %w", err)
	}
	c.onClose(eventLog.Close)
	c.Events = sse.NewBroker("events", eventLog)
	c.EventsLifecycle = sse.NewLifecycle()
	var socketsOnPostgres *pgxpool.Pool
	if cfg.Runtime.SocketBackplane == config.SocketBackplanePostgres {
		socketsOnPostgres = c.DB
	}
	c.Sockets = newSocketHub(c.RedisClient, socketsOnPostgres, c.Logger, allowedOrigins(c))

	if opts.WithStorage && cfg.Storage.Enabled() {
		fileStorage, err := storage.NewFileStorage(ctx, cfg.Storage.Provider, cfg.Storage.Config)
		if err != nil {
			return fmt.Errorf("initialize storage: %w", err)
		}
		c.Storage = fileStorage
		c.Logger.Info("storage initialized",
			slog.String("provider", string(cfg.Storage.Provider)),
			slog.String("bucket", cfg.Storage.BucketName),
		)
	}

	if opts.WithMetrics {
		// A dedicated registry rather than the global default: two containers in
		// one process (which is every test that builds one) would otherwise
		// fail on duplicate collector registration.
		registry := prometheus.NewRegistry()
		httpMetrics, err := metrics.NewHTTP(registry)
		if err != nil {
			return fmt.Errorf("initialize metrics: %w", err)
		}
		c.Metrics = httpMetrics
		c.MetricsRegistry = registry
	}

	if cfg.RateLimiter.Enabled {
		rateLimiter, err := buildRateLimiter(cfg.RateLimiter, c.MetricsRegistry, c.RedisClient, sharedSecret(cfg.Auth))
		if err != nil {
			return fmt.Errorf("initialize rate limiter: %w", err)
		}
		c.RateLimiter = rateLimiter
		c.onClose(rateLimiter.Close)
		c.Logger.Info("rate limiter enabled",
			slog.Int("requests", cfg.RateLimiter.RequestsPerTimeFrame),
			slog.Duration("per", cfg.RateLimiter.TimeFrame),
			slog.Int("auth_requests_per_minute", cfg.RateLimiter.AuthRequestsPerMinute),
			slog.String("keyed_by", rateLimiterKeyDescription(cfg.RateLimiter)),
			slog.Bool("shared_across_replicas", c.RedisClient != nil),
			slog.Any("rules", rateLimiter.Rules()),
		)
	}

	return nil
}

// buildRateLimiter assembles the rule table.
//
// Two rules, because they answer different questions. The general one caps how
// much of the API any one caller may use. The auth one caps guesses at
// credentials, which is a volume attack and needs a much tighter bound than a
// browser loading a page does. Both apply to a request that matches both, and
// the tighter one governs.
//
// Everything the limiter needs to reject a request is decided here, at startup:
// a bad selector, an incoherent quota or a malformed proxy range fails now,
// with an error naming the problem, rather than on the first request.
//
// With Redis the replicas share each quota: every one reports what it is
// asked for and hands out its share, so the total stays at the configured
// rate however many replicas there are. Redis is never asked on a request;
// when it stops answering, each replica limits on its own and says so.
func buildRateLimiter(cfg config.RateLimiterConfig, registry *prometheus.Registry, redisClient *goredis.Client, secret string) (*ratelimit.Limiter, error) {
	key := ratelimit.ByPeer()
	if len(cfg.TrustedProxies) > 0 {
		key = ratelimit.ByIP(cfg.TrustedProxies...)
	}

	rlCfg := ratelimit.Config{
		Rules: []ratelimit.Rule{
			{
				// Credential endpoints, by address. Not by account: an attacker
				// guessing passwords supplies a different account every time,
				// and would get a fresh counter for each.
				Name:     "auth",
				Selector: "POST /v1/auth/",
				Quota:    ratelimit.PerMinute(cfg.AuthRequestsPerMinute),
				Key:      key,
			},
			{
				Name:  "general",
				Quota: ratelimit.Per(cfg.RequestsPerTimeFrame, cfg.TimeFrame),
				Key:   key,
			},
		},
	}

	// Metrics matter more here than anywhere else in the application: this is
	// the one component whose job is to refuse requests, so "is it refusing the
	// wrong ones" has to be answerable. Compare denied against shadow_denied
	// before tightening a limit, and watch store_saturated, which is the only
	// way this component can refuse a caller for a reason unrelated to its
	// quota.
	if registry != nil {
		exporter, err := ratelimitprom.New(registry, ratelimitprom.Options{Namespace: "medusa"})
		if err != nil {
			return nil, fmt.Errorf("rate limiter metrics: %w", err)
		}
		rlCfg.Metrics = exporter.Metrics()
	}

	if redisClient != nil {
		backend, err := ratelimitredis.New(redisClient, ratelimitredis.Options{Prefix: rateLimitKeyPrefix})
		if err != nil {
			return nil, fmt.Errorf("rate limiter backend: %w", err)
		}
		rlCfg.Backend = backend
		rlCfg.ClusterKey = rateLimiterClusterKey(secret)
	}

	return ratelimit.NewWith(rlCfg)
}

// newJWT builds the signer of the access tokens from the keys configured.
// The private keys come first: when there are any the first one signs, and
// the secret only verifies the tokens it signed before them.
func newJWT(cfg config.AuthConfig) (*auth.JWT[int64], error) {
	var keys []auth.SigningKey
	if cfg.JwtPrivateKeys != "" {
		parsed, err := auth.ParseKeys(cfg.JwtPrivateKeys)
		if err != nil {
			return nil, fmt.Errorf("JWT_PRIVATE_KEYS: %w", err)
		}
		keys = parsed
	}
	if cfg.JwtSecret != "" {
		keys = append(keys, auth.SecretKey(cfg.JwtSecret))
	}
	return auth.NewJWTWithKeys[int64](keys, auth.WithIssuer(cfg.JwtIssuer))
}

// sharedSecret is what every replica holds and nobody outside knows: the
// JWT secret while there is one, the private keys otherwise.
func sharedSecret(cfg config.AuthConfig) string {
	if cfg.JwtSecret != "" {
		return cfg.JwtSecret
	}
	return cfg.JwtPrivateKeys
}

// rateLimiterClusterKey is the secret every replica names a counter with in
// Redis. It has to be the same on all of them and unknown outside, which is
// what the keys of the tokens already are: this derives a key of its own
// from them, so the limiter needs no variable and never holds a signing key.
// When they change the counters start again.
func rateLimiterClusterKey(secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("medusa rate limiter cluster key"))
	return hex.EncodeToString(mac.Sum(nil))
}

// eventLog is where published events are kept for the streams to read.
type eventLog interface {
	sse.Log
	Close() error
}

// newEventLog keeps events in the Redis stream at key when Redis is configured, so an
// event published on one replica reaches the clients connected to every
// other, and a client that reconnects to another replica resumes from its
// cursor. Without Redis the log is in memory and the events stay in the
// process that published them.
func newEventLog(ctx context.Context, redisClient *goredis.Client, key string, logger *slog.Logger) (eventLog, error) {
	retention := sse.Retention{For: eventRetention}
	if redisClient == nil {
		return sse.NewMemoryLog(retention), nil
	}
	return redislog.New(ctx, redisClient, key, retention, redislog.WithLogger(logger))
}

// rateLimiterKeyDescription is for the startup log. Which address a limiter
// counts by is the thing most worth seeing in a log line, because getting it
// wrong is silent in one direction and obvious in the other.
func rateLimiterKeyDescription(cfg config.RateLimiterConfig) string {
	if len(cfg.TrustedProxies) == 0 {
		return "connection address (no trusted proxies declared, forwarding headers ignored)"
	}
	return fmt.Sprintf("client address behind trusted proxies %v", cfg.TrustedProxies)
}

// buildHealthService registers a readiness check per external dependency.
//
// Object storage is deliberately left out: the client validates connectivity at
// initialization and handles errors per request, so a periodic check would only
// add latency to the readiness probe.
func (c *Container) buildHealthService() *health.Service {
	svc := health.New(healthCheckTimeout, health.WithGrace(c.Config.Runtime.ReadinessGrace))
	svc.Register("database", c.DB.Ping)

	if c.RedisClient != nil {
		svc.Register("redis", redis.Check(c.RedisClient))
	}

	return svc
}

// countSignIns counts the password sign-ins by how they ended and by
// whether the client was one the account knew, in account_sign_ins_total.
// A rise of "slowed" for unknown clients is someone guessing at accounts;
// for known ones it is owners who forgot their password.
func countSignIns(registry *prometheus.Registry) func(account.SignInResult, bool) {
	signIns := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "account_sign_ins_total",
		Help: "Password sign-ins, by result (accepted, refused, slowed, failed) and by whether the client was known to the account.",
	}, []string{"result", "client"})
	registry.MustRegister(signIns)

	return func(result account.SignInResult, knownClient bool) {
		client := "unknown"
		if knownClient {
			client = "known"
		}
		signIns.WithLabelValues(string(result), client).Inc()
	}
}

func (c *Container) buildServices() *Services {
	accountOpts := []account.Option{account.WithLoginThrottle(throttle.New(c.DB))}
	if c.MetricsRegistry != nil {
		accountOpts = append(accountOpts, account.WithOnSignIn(countSignIns(c.MetricsRegistry)))
	}
	if c.RedisClient != nil {
		users := redis.NewCache[user.User](c.RedisClient, c.Logger, userCachePrefix, userCacheTTL)
		accountOpts = append(accountOpts, account.WithUserCache(users))
	}

	return &Services{
		Account: account.NewService(c.Store, user.NewRepository(c.DB), session.NewRepository(c.DB), token.NewRepository(c.DB), identity.NewRepository(c.DB), c.JWT, c.Config.Auth.TokenExpiration, c.Config.Auth.RefreshExpiration, c.Config.Auth.RefreshReuseGrace, accountOpts...),
		Org:     org.NewService(c.Store, org.NewRepository(c.DB)),
	}
}

func (c *Container) buildHandlers() *Handlers {
	return &Handlers{
		Health:  health.NewHandler(c.HealthService),
		Account: account.NewHandler(c.Services.Account),
		Events:  events.NewHandler(c.Events, c.EventsLifecycle, c.JWT, c.streamTickets(), c.Config.Auth.TokenExpiration),
		Device:  device.NewHandler(c.Sockets, c.socketTickets(), c.Config.Auth.TokenExpiration),
		Org:     org.NewHandler(c.Services.Org),

		Providers: account.NewProviderHandler(c.Services.Account, c.Providers, c.signInStore(), c.Logger,
			c.Config.Mail.FrontendURL+signInLandingPath,
			// The cookie of a sign-in is only sent over https, except to an
			// API served over plain http, which only development allows.
			servedOverHTTPS(c.Config.Providers.PublicURL),
		),

		RequireVerifiedEmail: requireVerifiedEmail(c.Services.Account),
	}
}

// streamTickets issues the tickets that open an event stream, kept where
// oneTime says: every replica knows them when that is Redis or Postgres,
// so the stream can be opened on another replica than the one that issued
// the ticket.
func (c *Container) streamTickets() *auth.Tickets {
	return c.tickets(streamTicketPrefix, streamTicketPurpose)
}

// socketTickets issues the tickets that open a device's socket, kept as
// the stream's are. A ticket of one kind does not open the other.
func (c *Container) socketTickets() *auth.Tickets {
	return c.tickets(socketTicketPrefix, socketTicketPurpose)
}

func (c *Container) tickets(prefix, purpose string) *auth.Tickets {
	return auth.NewTickets(c.oneTime(prefix), purpose, auth.DefaultTicketTTL)
}

// oneTime keeps the values that are read once, apart from those of every
// other prefix: in Postgres when the deployment asked for it
// (TICKET_STORE), in Redis when there is one, and otherwise in this
// process, which is right for one replica only.
func (c *Container) oneTime(prefix string) auth.TicketStore {
	switch {
	case c.Config.Runtime.TicketStore == config.TicketStorePostgres:
		return onetime.New(c.DB, prefix)
	case c.RedisClient != nil:
		return redis.NewOneTime(c.RedisClient, prefix)
	}
	return auth.NewMemoryTicketStore()
}

// newSocketHub builds the hub of this replica's websockets. The replicas
// share which of them holds each socket, and reach each other, through
// Postgres when the deployment asked for it (pool is then not nil) and
// through Redis when there is one. With neither the hub reaches its own
// sockets, which is right for one replica only. The pages that may open a
// socket are the ones CORS allows to call the API.
func newSocketHub(client *goredis.Client, pool *pgxpool.Pool, logger *slog.Logger, origins []string) *ws.Hub {
	opts := []ws.Option{ws.WithOrigins(origins...)}
	switch {
	case pool != nil:
		opts = append(opts, ws.WithBackplane(backplane.New(pool, logger, socketBackplane)))
	case client != nil:
		opts = append(opts, ws.WithBackplane(redis.NewBackplane(client, socketPrefix)))
	}
	return ws.NewHub(logger, opts...)
}

// servedOverHTTPS reports whether rawURL, already validated by the
// configuration, is an https URL.
func servedOverHTTPS(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	return err == nil && parsed.Scheme == "https"
}

// signInStore keeps the sign-ins in progress and their codes, where oneTime
// says: with Redis or Postgres every replica knows them, so the provider
// can send the browser back to another replica than the one that started
// the sign-in.
func (c *Container) signInStore() account.OneTimeStore {
	return c.oneTime(signInPrefix)
}

// newSignInProviders builds the providers that have a client ID.
func newSignInProviders(cfg config.ProvidersConfig) ([]*oidc.Provider, error) {
	client := func(name string, provider config.ProviderConfig) oidc.Config {
		return oidc.Config{
			ClientID:     provider.ClientID,
			ClientSecret: provider.ClientSecret,
			RedirectURL:  cfg.PublicURL + fmt.Sprintf(providerCallbackPath, name),
		}
	}

	var providers []*oidc.Provider
	if cfg.Google.Enabled() {
		google, err := oidc.Google(client(oidc.NameGoogle, cfg.Google))
		if err != nil {
			return nil, err
		}
		providers = append(providers, google)
	}
	if cfg.Microsoft.Enabled() {
		microsoft, err := oidc.Microsoft(cfg.Microsoft.Tenant, client(oidc.NameMicrosoft, cfg.Microsoft.ProviderConfig))
		if err != nil {
			return nil, err
		}
		providers = append(providers, microsoft)
	}
	if cfg.GitHub.Enabled() {
		github, err := oidc.GitHub(client(oidc.NameGitHub, cfg.GitHub))
		if err != nil {
			return nil, err
		}
		providers = append(providers, github)
	}
	return providers, nil
}

// newMailSender picks the SMTP server when one is configured. Without one the
// messages go to the log, which the configuration refuses in production.
func newMailSender(cfg config.MailConfig, logger *slog.Logger) (mail.Sender, error) {
	if !cfg.Enabled() {
		return mail.NewLog(logger, mail.WithFrom(cfg.From)), nil
	}

	opts := []mail.Option{mail.WithFrom(cfg.From)}
	if cfg.WithoutTLS {
		opts = append(opts, mail.WithoutTLS())
	}
	sender, err := mail.NewSMTP(cfg.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("initialize mail: %w", err)
	}
	return sender, nil
}

// LeaveRotation makes /ready answer 503 and waits the configured drain
// delay, so the load balancer stops routing here before the server closes its
// listener. It is the first shutdown hook.
func (c *Container) LeaveRotation(ctx context.Context) error {
	delay := c.Config.Runtime.DrainDelay
	if delay > 0 {
		c.Logger.Info("leaving rotation", slog.Duration("delay", delay))
	}
	return c.HealthService.Drain(ctx, delay)
}

// DrainConnections ends what the HTTP server cannot end by itself, the
// event streams and the websockets, both within the one drain timeout.
func (c *Container) DrainConnections(ctx context.Context) error {
	var streams, sockets error

	var drains sync.WaitGroup
	drains.Go(func() { streams = c.DrainEventStreams(ctx) })
	drains.Go(func() { sockets = c.DrainSockets(ctx) })
	drains.Wait()

	return errors.Join(streams, sockets)
}

// DrainSockets closes every websocket of this replica with the status that
// tells its client to connect again, which it then does on a replica that
// stays. A socket is not a request the HTTP server waits for: without this
// they would be cut with no close at all when the process exits. A device
// that is gone without having said so does not answer the close: when the
// time is up the hub cuts those, which is not a failed shutdown.
func (c *Container) DrainSockets(ctx context.Context) error {
	if c.Sockets == nil {
		return nil
	}

	// With no socket open the drain still runs: from here on the hub opens
	// none.
	timeout := c.Config.Runtime.DrainTimeout()
	if open := c.Sockets.Len(); open > 0 {
		c.Logger.Info("draining websockets", slog.Int("open", open), slog.Duration("timeout", timeout))
	}

	drainCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := c.Sockets.Drain(drainCtx); err != nil {
		return fmt.Errorf("drain websockets: %w", err)
	}
	return nil
}

// DrainEventStreams ends every open SSE session.
//
// It has to run before the HTTP server shuts down, which is why it is wired as
// an onStop hook rather than a Close closer: an SSE response never completes on
// its own, and http.Server.Shutdown waits for in-flight requests. Without this,
// every deploy with a connected client would stall for the server's full
// shutdown timeout and then cut the streams anyway.
func (c *Container) DrainEventStreams(ctx context.Context) error {
	if c.EventsLifecycle == nil {
		return nil
	}

	open := c.EventsLifecycle.NodeSessionCount()
	if open == 0 {
		return nil
	}

	timeout := c.Config.Runtime.DrainTimeout()
	c.Logger.Info("draining event streams", slog.Int("open", open), slog.Duration("timeout", timeout))

	drainCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := c.EventsLifecycle.Shutdown(drainCtx); err != nil {
		return fmt.Errorf("drain event streams: %w", err)
	}

	return nil
}

// onClose registers a cleanup function to run on Close.
func (c *Container) onClose(fn func() error) {
	c.closers = append(c.closers, fn)
}

// Close releases every resource the container holds, in reverse order of
// acquisition, and returns all failures joined together. It is idempotent.
func (c *Container) Close() error {
	var errs []error

	for i := len(c.closers) - 1; i >= 0; i-- {
		errs = append(errs, c.closers[i]())
	}
	c.closers = nil

	return errors.Join(errs...)
}

// HasStorage reports whether object storage is available.
func (c *Container) HasStorage() bool { return c.Storage != nil }
