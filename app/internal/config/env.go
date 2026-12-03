package config

import "time"

// Names of the environment variables read by Load.
const (
	envAppEnv = "APP_ENV"

	envHost            = "HOST"
	envPort            = "PORT"
	envWorkerPort      = "WORKER_PORT"
	envAdminPort       = "ADMIN_PORT"
	envQueueAdminToken = "QUEUE_ADMIN_TOKEN" //nolint:gosec // G101: the name of a variable, not a credential

	envDatabaseURL = "DATABASE_URL"
	envRedisURL    = "REDIS_URL"

	envMailURL        = "MAIL_URL"
	envMailFrom       = "MAIL_FROM"
	envMailWithoutTLS = "MAIL_WITHOUT_TLS"
	envFrontendURL    = "FRONTEND_URL"

	envJWTSecret            = "JWT_SECRET"
	envJWTPrivateKeys       = "JWT_PRIVATE_KEYS"
	envJWTIssuer            = "JWT_ISSUER"
	envJWTTokenExpiration   = "JWT_TOKEN_EXPIRATION" //nolint:gosec // G101: the name of a variable, not a credential
	envJWTRefreshExpiration = "JWT_REFRESH_EXPIRATION"
	envJWTRefreshReuseGrace = "JWT_REFRESH_REUSE_GRACE"

	envPublicURL = "PUBLIC_URL"

	envGoogleClientID        = "AUTH_GOOGLE_CLIENT_ID"
	envGoogleClientSecret    = "AUTH_GOOGLE_CLIENT_SECRET" //nolint:gosec // G101: the name of a variable, not a credential
	envMicrosoftTenant       = "AUTH_MICROSOFT_TENANT"
	envMicrosoftClientID     = "AUTH_MICROSOFT_CLIENT_ID"
	envMicrosoftClientSecret = "AUTH_MICROSOFT_CLIENT_SECRET" //nolint:gosec // G101: the name of a variable, not a credential
	envGitHubClientID        = "AUTH_GITHUB_CLIENT_ID"
	envGitHubClientSecret    = "AUTH_GITHUB_CLIENT_SECRET" //nolint:gosec // G101: the name of a variable, not a credential

	envCORSAllowedOrigins = "CORS_ALLOWED_ORIGINS"

	envShutdownTimeout = "SHUTDOWN_TIMEOUT"
	envDrainDelay      = "SHUTDOWN_DRAIN_DELAY"
	envScheduleZone    = "SCHEDULE_TIME_ZONE"
	envSocketBackplane = "SOCKET_BACKPLANE"
	envTicketStore     = "TICKET_STORE"
	envReadinessGrace  = "READINESS_GRACE"
	envRequestTimeout  = "REQUEST_TIMEOUT"
	envMaxRequestBody  = "MAX_REQUEST_BODY_BYTES"
	envDocsEnabled     = "DOCS_ENABLED"

	envRateLimiterEnabled        = "RATE_LIMITER_ENABLED"
	envRateLimiterRequests       = "RATE_LIMITER_REQUESTS_PER_TIME_FRAME"
	envRateLimiterTimeFrame      = "RATE_LIMITER_TIME_FRAME"
	envRateLimiterTrustedProxies = "RATE_LIMITER_TRUSTED_PROXIES"
	envRateLimiterAuthRequests   = "RATE_LIMITER_AUTH_REQUESTS_PER_MINUTE"

	envStorageProvider        = "STORAGE_PROVIDER"
	envStorageBucketName      = "STORAGE_BUCKET_NAME"
	envStorageAccountID       = "STORAGE_ACCOUNT_ID"
	envStorageAccessKeyID     = "STORAGE_ACCESS_KEY_ID"
	envStorageSecretAccessKey = "STORAGE_SECRET_ACCESS_KEY"
	envStoragePublicDomain    = "STORAGE_PUBLIC_DOMAIN"
	envStorageUsePublicURL    = "STORAGE_USE_PUBLIC_URL"
)

// Values applied when the corresponding variable is unset or empty.
const (
	defaultHost = "localhost"
	defaultPort = 8000

	// defaultReadinessGrace covers three probes five seconds apart.
	defaultReadinessGrace = 15 * time.Second

	// defaultWorkerPort is where the worker serves its metrics and health.
	defaultWorkerPort = 8001

	// defaultFrontendURL is where a frontend runs on a developer's machine.
	defaultFrontendURL = "http://localhost:3000"

	defaultJWTIssuer         = "medusa"
	defaultTokenExpiration   = 15 * time.Minute
	defaultRefreshExpiration = 7 * 24 * time.Hour

	// defaultShutdownTimeout is the budget for draining in-flight work. It has
	// to fit inside the orchestrator's termination grace period, which is only
	// 10s for `docker stop` and 30s for Kubernetes by default.
	defaultShutdownTimeout = 10 * time.Second

	// defaultRequestTimeout bounds the work done for one request. Under the
	// server's write timeout, so a slow handler gets a 503 problem instead of
	// a cut connection.
	defaultRequestTimeout = 30 * time.Second

	// defaultMaxRequestBody caps a JSON request body at 1 MiB. Without a cap the
	// server will read whatever a client sends into memory.
	defaultMaxRequestBody = 1 << 20

	defaultRateLimiterEnabled   = true
	defaultRateLimiterRequests  = 100
	defaultRateLimiterTimeFrame = time.Minute

	// defaultRateLimiterAuthRequests is deliberately far below the general
	// limit. Credential endpoints are the one place where the attacker's goal is
	// volume, and the general limit is sized for a browser loading a page, not
	// for someone guessing passwords.
	defaultRateLimiterAuthRequests = 10
)

// minJWTSecretLength is the shortest secret accepted in production. HS256 keys
// shorter than the 256-bit digest weaken the signature, so anything under 32
// bytes is rejected instead of silently deployed.
const minJWTSecretLength = 32

// exampleJWTSecret is the JWT_SECRET of .env.example. Anyone can read it, so
// it is refused outside development. A test keeps the two equal.
const exampleJWTSecret = "development-only-secret-do-not-deploy"
