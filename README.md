# Medusa

Medusa is a set of small Go packages for building HTTP APIs on Gin. The core does one job per package, takes standard library types, and can be used without the rest. Batteries for the parts most APIs need (Postgres, authentication) are separate modules: an app downloads only the ones it imports.

```sh
go get github.com/imlargo/medusa            # core
go get github.com/imlargo/medusa/postgres   # battery: pgx pool, goose migrations, test databases
go get github.com/imlargo/medusa/api        # battery: typed routes and OpenAPI 3.1, on Huma
go get github.com/imlargo/medusa/auth       # battery: JWT and its middleware
go get github.com/imlargo/medusa/auth/oidc  # battery: sign-in at Google, Microsoft, GitHub or any OpenID Connect issuer
go get github.com/imlargo/medusa/env        # battery: typed environment variables
go get github.com/imlargo/medusa/storage    # battery: S3-compatible object storage
```

Requires Go 1.27. Each module has its own `CHANGELOG.md` and releases (`v0.1.0` for the core). Medusa is pre-1.0, so minor versions may break the API; `v0.0.1` predates this layout.

## Core packages

| Package | What it does | Depends on Gin |
|---|---|---|
| `medusa` | `Context` (extends `*gin.Context`), `Handle*` adapters for handlers that return `(result, error)`, response writers | yes |
| `apperr` | Application errors independent of the transport: a kind, a stable `domain.rule` code, a client-safe message, invalid fields, and a cause that never reaches the client | no |
| `httperr` | Reports application errors over HTTP: kind to status, RFC 9457 problem details (`application/problem+json`) | no |
| `middleware` | Request ID, secure headers, panic recovery, request deadline, CORS, body limit, Prometheus metrics, rate limiting, API keys | yes |
| `health` | Readiness checks as plain functions, plus `/health` and `/ready` handlers | handlers only |
| `httpserver` | Serves any `http.Handler` with timeouts and graceful shutdown | no |
| `lifecycle` | Runs servers, start and stop hooks, and shuts down on SIGINT/SIGTERM | no |
| `job` | Periodic background work managed by `lifecycle`: no overlapping runs, panics contained, cancelled and awaited on shutdown | no |
| `metrics` | HTTP request counters and histograms in Prometheus | no |
| `flags` | Feature flags by a stable percentage or a list of keys, read from a loader and kept in memory | no |
| `webhook` | Signs and verifies webhooks and service callbacks (Standard Webhooks), and plain HMAC header schemes | no |
| `httpclient` | Calls to other services: timeout, capped bodies, retries only for idempotent requests, a circuit breaker, the request ID sent along, failures as application errors | no |
| `httpclient/httpclienttest` | A transport for tests: answers by method and path, keeps the requests, fails the test on a call nothing was set for | no |

## Batteries

Each is its own module, with its own dependencies and versions. Choosing one is choosing its library, so its API uses that library's types.

| Module | What it does | Brings in |
|---|---|---|
| `postgres` | `Open` (pool, ping, slow query log), `Migrate` (goose over any `fs.FS`), `Conn` (pool or transaction), `IsNoRows`, `IsUniqueViolation` | pgx v5, goose |
| `postgres/pgtest` | `New(t, migrations)`: a fresh migrated database per test on `TEST_DATABASE_URL` | (same module) |
| `postgres/queue/queuetest`, `postgres/events/eventstest` | For tests: read what was enqueued or published, and run one job at a time in the test's goroutine | (same module) |
| `postgres/events` | Events to several consumers through the queue: published in the writer's transaction, one retried delivery per subscriber | (same module) |
| `postgres/flagstore` | Feature flags in a table, changed without a deploy | (same module) |
| `postgres/backplane` | The backplane of the websocket hubs for a deployment without Redis: claims in a table, messages by `LISTEN/NOTIFY` | (same module) |
| `postgres/idempotency` | Stored answers for requests sent with an `Idempotency-Key` | (same module) |
| `postgres/onetime` | Values read once (stream and socket tickets, sign-ins in progress), shared by the replicas of a deployment without Redis | (same module) |
| `postgres/queue` | A job queue: enqueued in the caller's transaction, claimed with leases, retried, periodic jobs once per cluster | (same module) |
| `auth` | The caller as a `Principal` in the context: bearer tokens (`JWT[S]`, signed with a secret or with Ed25519 key pairs that rotate and are published as a JWKS), tokens of another issuer (`Verifier[S]`) and API keys per client tried in order, scopes with `Require`, the permissions of a role with `RequirePermission`, the tenant per request with `Enrich` | golang-jwt v5 |
| `auth/oidc` | Sign-in at an identity provider: Google, Microsoft, GitHub or any OpenID Connect issuer, with PKCE, state, nonce and the ID token verified. Returns who signed in; the application decides which account that is | go-oidc v3, x/oauth2 |
| `auth/oidc/oidctest` | An OpenID Connect issuer on a local server, for tests | (same module) |
| `api` | The API contract, FastAPI style: one typed input per route drives binding, validation, OpenAPI 3.1 and the documented errors; resources answered without an envelope | Huma v2 |
| `storage` | S3-compatible object storage (Cloudflare R2): uploads (sized, streamed, presigned), downloads, head, copy, list, bulk delete, key validation | AWS SDK v2 |
| `tracing` | OpenTelemetry traces across requests, statements, jobs and outbound calls, exported over OTLP | OpenTelemetry |
| `redis` | A client opened from a URL and checked, a typed cache with single-flight loading, messages between replicas, and the backplane of the websocket hubs | go-redis v9 |
| `ws` | Websockets every replica can reach: a hub per replica holds the connections, each under a key, and any replica writes to one or asks it something and gets the reply. Closed with a reason to reconnect on shutdown | coder/websocket |
| `ws/wstest` | A backplane in memory, for tests with several hubs | (same module) |
| `mail` | Email as a `Message` and a `Sender`: SMTP for production, the log for development, and whether a failure is worth a retry. Templates in HTML and text with a layout, checked when they are loaded and previewed in development | go-mail |
| `mail/mailtest` | A `Sender` for tests that keeps the messages and refuses what a real one refuses | (same module) |
| `env` | Typed environment variables with a `.env` fallback, reporting every problem at once | godotenv |

## The `medusa` command

A battery never imports another, so `auth` defines the stores it needs and the application implements them on its database. `medusa gen auth` writes that code into an application: the tables, sqlc queries and repositories of refresh tokens, of one-time tokens (the tokens of a password reset or an email verification) and of sign-in provider identities, as three features under `internal/`. The users table and what the application does with the stores stay its own.

```sh
go install github.com/imlargo/medusa/cmd/medusa@latest
medusa gen auth          # in the application's module, or with -dir
```

It only creates files. One the application already has is left as it is, so running it again is safe. It prints what is left to do by hand: the modules to `go get` (`auth` v0.6.0 or later), the blocks of `sqlc.yaml`, the migration history, the wiring and the calls the application makes.

## Example

```go
var errNotAllowed = apperr.PermissionDenied("greeting.name_reserved", "that name is reserved")

type greeting struct {
    Name string `json:"name" binding:"required"`
}

func greet(ctx *medusa.Context, in *greeting) (string, error) {
    if in.Name == "admin" {
        return "", errNotAllowed
    }
    return "hello " + in.Name, nil
}

func run(ctx context.Context) error {
    logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))

    router := gin.New()
    router.Use(middleware.RequestID(), middleware.BodyLimit(1<<20))
    router.POST("/greet", medusa.Handle(greet))

    app := lifecycle.New(
        lifecycle.WithLogger(logger),
        lifecycle.WithServer(httpserver.New(router, logger, httpserver.WithPort(8080))),
    )
    return app.Run(ctx)
}
```

`medusa.Handle` binds and validates the body, calls the handler, and writes the response. A returned `*apperr.Error` sets the status through its kind and is sent as an RFC 9457 problem with its code. Any other error becomes a 500, and its cause goes to Gin's error list for the access log, never into the response.

## Repository layout

The repository holds several modules, tied together by a committed `go.work`:

- `/` is the core, `github.com/imlargo/medusa`.
- `postgres/` and `auth/` are the batteries, `github.com/imlargo/medusa/postgres` and `github.com/imlargo/medusa/auth`.
- `cmd/medusa/` is the `medusa` command, `github.com/imlargo/medusa/cmd/medusa`.
- [`app/`](app/README.md) is an API built on them, `github.com/imlargo/medusa/app`. It is a working application and the starting point for new ones.

From the root, `go test ./... ./api/... ./auth/... ./auth/oidc/... ./cmd/medusa/... ./env/... ./mail/... ./postgres/... ./redis/... ./storage/... ./tracing/... ./ws/... ./app/...` checks every module against this checkout. `./...` alone stops at the nested modules.

Where new code goes, step-by-step recipes and the repo rules are in [AGENTS.md](AGENTS.md). Project status is in [context.md](context.md).

## License

MIT, see [LICENSE](LICENSE).
