# Roadmap

Where Medusa is going and how the work is run. Status and context live in [context.md](../context.md); the decisions behind what is built are in [adr/](adr/).

The goal: a batteries-included Go framework on Gin whose batteries are opt-in (ADR 0002), so that the code most APIs need is written once, here, and never again in each app. Its model is FastAPI: types are the single source of truth for validation, documentation and errors, and the short way to write something is also the safe one.

## Where it stands (2026-12-03)

On `main` and released: the core `v0.9.0`, `api/v0.2.0`, `auth/v0.6.0`, `auth/oidc/v0.1.0`, `env/v0.1.0`, `mail/v0.3.0`, `postgres/v0.10.0`, `redis/v0.3.0`, `storage/v0.2.0`, `tracing/v0.1.0`, `ws/v0.1.0`, `cmd/medusa/v0.1.0`.

- Medusa separated from the app (ADR 0001); pgx + sqlc + goose instead of GORM.
- Core: `medusa`, `apperr`, `httperr`, `middleware`, `health`, `httpserver`, `lifecycle`, `job`, `metrics`. The core no longer pulls the AWS SDK or godotenv.
- Batteries: `auth`, `env`, `postgres` (+ `pgtest`), `storage` (ADR 0002).
- Errors as declared `apperr` values, RFC 9457 responses, app by feature (ADR 0003).
- CI (`.github/workflows/ci.yml`) checks every module on its own: tidy, vet, `go test -race -shuffle=on` against a real Postgres with the database tests required, golangci-lint v2, govulncheck, and the Docker build.

### Is it a base for large APIs?

An independent review of the code (2026-11-03) found the core sound. The error model, the module boundaries, goroutine ownership, graceful shutdown and the database test setup are better than most in-house Go toolkits, and none of what is missing needs a redesign. It found ten bugs, all fixed:

- panics escaped the access log, the metrics and the problem format;
- validation errors named Go fields instead of JSON fields;
- an unparsable query parameter was reported as a malformed body;
- `/ready` sent driver errors (hosts, users) to the public;
- `postgres.Open` overwrote pool settings given in the URL;
- passwords over 72 bytes answered 500;
- login timing revealed which emails exist;
- a signal at startup could hang shutdown;
- `Sort` accepted any column when no allow list was given;
- the transaction recipe led to an import cycle (documented in AGENTS.md).

What still stands between it and large production use, in order:

1. Per-process state: rate limits and SSE (phase 4).

Closed since the review: access and refresh tokens told apart (1.1), the caller in the context with scopes (1.5), a job queue (2.4), shutdown coordinated with readiness (1.6), a deadline on every request (1.7), secure headers (1.8), the error catalog (1.4), and `storage` and `env` as batteries (2.7, 2.2).

## First consumer: Butter's backend

Butter's backend is being designed on Medusa as three deployables: `api` (HTTP, phone-agent websockets, SSE), `worker` (queued and scheduled jobs, event handlers) and `engine` (a media service with its own database that takes a resolved spec over HTTP and returns artifacts through presigned URLs and a signed callback). An audit of Medusa against that design (2026-11-27) found twelve gaps. They set the order of the work, ahead of the phase order below:

| Order | Gap | Items | Issue |
|---|---|---|---|
| a | A job queue with a `worker` entrypoint (done) | 2.4, 4.1 | #22 |
| a | Presigned uploads, streams, head, copy and list in `storage` (done) | 2.11 | #23 |
| a | The caller in `context.Context`, scopes, access and refresh tokens (done; password hashing and OIDC of 2.3 remain) | 1.1, 1.5, 2.3 | #24 |
| a | An outbound HTTP client (done) | 2.6 | #25 |
| b | Service-to-service auth: keys per client, signed callbacks (done) | 2.12 | #26 |
| b | Inbound webhooks verified and stored before processing (done) | 2.9 | #27 |
| b | Observability beyond HTTP (done) | 3.3, 3.5 | #28 |
| c | Events through a transactional outbox (done) | 2.13 | #29 |
| c | More than one replica: `redis`, rate limits, SSE (done) | 2.5, 4.2, 4.3 | #30 |
| c | Websockets reachable from any replica | 4.5 | #77 |
| c | Module boundaries at scale (done) | 2.14 | #31 |
| c | The API contract: typed input, cursors, docs, stored idempotency results (done) | 2.1, 5.1, 5.2, 5.3 | #32 |
| c | Feature flags and mail (done) | 2.15, 2.10 | #33 |

Order a is what nothing can be built without. Order b is built with the engine as first consumer: it is small, has its own database and needs no user auth. Order c is built with Butter's `api` and `worker`.

## Phases

Each item has an ID for its issue, a size (S: under a day, M: days, L: a week or more) and what it depends on. Within a phase, items are in the order to take them.

### Phase 0: Ship what exists

| ID | Item | Size | Depends on | Status |
|---|---|---|---|---|
| 0.1 | **CI** for every module: tidy, vet, `-race -shuffle`, Postgres with `REQUIRE_DB_TESTS=1`, govulncheck, Docker build | M | | Done |
| 0.2 | **golangci-lint v2** with `.golangci.yml`, code at zero findings | M | 0.1 | Done |
| 0.3 | **Vulnerable dependencies**: quic-go, aws s3 and eventstream (Dependabot), x/net 0.60.0 and the Go 1.27.3 toolchain (govulncheck) | S | 0.1 | Done |
| 0.4 | **End to end on a real database**: register, login and the signed-in user through the router and middleware, against Postgres in CI (`TestAccountFlow`). There is no deployed database to check, so the GORM copy is moot | S | 0.1 | Done |
| 0.5 | **PR and merge**, with the breaking changes listed for API clients: the error format (ADR 0003) and the token format (`sub`, `iss`; everyone signs in again once). No clients run it (D5), so no migration window. | S | | Done |
| 0.6 | **First releases**: a `CHANGELOG.md` per module, `release.yml`, the core and every battery at `v0.1.0`, `auth` on the released core | S | 0.5 | Done |

### Phase 1: Security and contract gaps

| ID | Item | Size | Depends on | Status |
|---|---|---|---|---|
| 1.1 | **Access and refresh tokens told apart**: refresh tokens are opaque values in the app's store, rotated by `auth.Refresher`, with `POST /v1/auth/refresh` and `/v1/auth/logout` (D1). | M | 0.6 | Done (`auth/v0.2.0`) |
| 1.2 | **Password policy** at registration, as a rule with its declared error. | S | | Done: `auth/password` (argon2id, 12 to 128 characters, bcrypt hashes upgraded at sign-in) |
| 1.3 | **Server timeouts**: read, write and idle defaults in `httpserver`; long routes extend their own deadline | M | | Done |
| 1.4 | **Error code catalog**: a test that finds every declared `apperr` error, fails on duplicate codes, and generates `app/api/errors.md`. It later feeds the error responses in the OpenAPI spec (2.1). | M | | Done (`apperr.Declared`, `TestErrorCatalog`) |
| 1.5 | **The caller in `context.Context`**: `auth` puts a `Principal` (subject, tenant or workspace, scopes, method) in the request context, so services and jobs see who acts, and `auth.Require(scopes...)` guards routes. A job carries the principal that enqueued it. Casbin, OpenFGA or Cerbos stay recipes, not batteries. | M | | Done (ADR 0005, `auth/v0.2.0`) |
| 1.6 | **Shutdown that drains**: on SIGTERM `/ready` answers 503 and the server waits a configurable delay before closing the listener, so the load balancer stops sending first. | S | | Done (`SHUTDOWN_DRAIN_DELAY`) |
| 1.7 | **Request deadline** middleware: every request's context gets a deadline, and an expired one is `server.timeout` (503). | S | | Done (`REQUEST_TIMEOUT`) |
| 1.8 | **Headers**: CORS allows `X-Request-ID` and `X-API-Key` and exposes `X-Request-ID`, `Retry-After` and the rate-limit headers; `X-Content-Type-Options: nosniff` on every response; `http.CrossOriginProtection` when auth uses cookies. | S | | Done. `CrossOriginProtection` is not needed: browsers send bearer tokens, not cookies (D10) |

### Phase 2: Batteries

Each one is an opt-in module (ADR 0002), built with the app as its first consumer. The ecosystem research (2026-11-03) shaped this phase: take the ideas of FastAPI and Huma, build on the libraries the industry already maintains, and write ourselves only what is small.

| ID | Item | Size | Depends on |
|---|---|---|---|
| 2.1 | **`api` battery: typed operations, FastAPI style.** One input struct (path, query, header and body tags) drives binding, validation, OpenAPI 3.1 served at startup, security schemes and the error responses. Built on Huma through its Gin adapter, so Gin stays the router and routes move one at a time; `apperr` renders through Huma's error hook. Replaces swag and `make docs`. Routes answer with the resource itself, without the `{success, message, data}` envelope (decided 2026-11-28). Done as the `api` battery (ADR 0008). | L | 1.4 |
| 2.2 | **`env`** (named so it does not clash with the app's `config`): env loading with a `.env` fallback, typed getters, one error listing every problem. Extracted from `app/internal/config`. `cmd/migrate` stops needing `JWT_SECRET`. Done. | M | |
| 2.3 | **Auth battery v1**, split so heavy dependencies stay opt-in. Needs D1, D2, D6. `auth/oidc` is its own module. **Never built:** an authorization server or OIDC provider, SAML, SCIM, our own crypto, or a user admin UI. Apps that need SSO or share one login across apps use an IdP (Zitadel, Ory, Keycloak) and only the verifier. | L | 1.5 |
| 2.4 | **`queue` battery**: Postgres jobs enqueued in the same transaction as the write that causes them, with leases, retries with backoff, a visible failed state, concurrency per queue, and metrics for depth, age and wait. The app template gains `cmd/worker`. Written here on `SKIP LOCKED` with lease tokens (D7, ADR 0004), not on River. Done as `postgres/queue` with cron schedules, `Failed`/`Retry` and Prometheus metrics (`postgres/v0.2.0`; `metrics.NewJobs` is in the core since `v0.3.0`). | L | |
| 2.5 | **`redis` battery**: client from a URL with a health check, cache helpers (`Get`/`Set`/`Delete`, `Remember` with single flight) and pub/sub. The app's `database/redis.go` moves here. It is what 4.2, 4.3 and 4.5 build on. Done as the `redis` battery. | M | |
| 2.6 | **`httpclient`** (core, standard library only): outbound client with a timeout and `ctx` always, capped bodies, status errors as `apperr`, retries only for idempotent requests, and the request ID sent on every call. Done (core `v0.2.0`). | M | |
| 2.7 | **`storage` out of the core** into its own battery, so an API without object storage stops downloading the AWS SDK. Breaking for the core. Done. | S | |
| 2.8 | **Test kit**: `pgtest` starts a Postgres container (testcontainers-go) when `TEST_DATABASE_URL` is empty, and clones a migrated template database instead of migrating per test. Migrations take goose's session lock. Done but the container, which adds a dependency. | M | |
| 2.9 | **`webhook`**: signed delivery out and verification in, on the Standard Webhooks spec, delivered as `queue` jobs. Inbound webhooks (Stripe, cal.com, a posting provider) are verified and stored before they are processed, so a failed handler is retried from the stored event. Done as a core package (standard library only) plus a recipe: the stored event is a `queue` job with a `Unique` key. Stripe's own scheme is left to its SDK. | M | 2.4 |
| 2.10 | **`mail`**: a `Sender` interface, SMTP (wneessen/go-mail) and a development sender that logs, sent as `queue` jobs. Done as the `mail` battery: a `Message` is plain data, so it is a job's payload, and `IsPermanent` tells the queue when not to retry. | S | 2.4 |
| 2.11 | **`storage` for uploads that skip the API**: presigned PUT, upload of a stream of unknown size (multipart), `Head` and `Exists`, `Copy`, `List` by prefix. Done (`storage/v0.2.0`). Presigned multipart for browsers is not built: Butter's largest upload is 1 GB, and a single PUT takes 5 GiB. | M | |
| 2.12 | **Service-to-service auth**: API keys per client (a key store, not one static key) with the client as the `Principal`, and signed callbacks between services (HMAC over the body with a timestamp, the Standard Webhooks scheme of 2.9). Done: `auth.APIKeys` and `webhook.Signer`/`Verifier`. | M | 1.5 |
| 2.13 | **`events`: a transactional outbox with several consumers per event.** A fact is written in the same transaction as the change; a dispatcher delivers it at least once to each registered handler, retried independently and idempotent by event and handler. On top of `queue`. Done as `postgres/events` (ADR 0006, `postgres/v0.3.0`). | L | 2.4 |
| 2.14 | **Module boundaries at scale**: each feature owns its tables, queries and migrations (one sqlc package per feature, no single `store.Store` that imports them all), with a lint rule that fails a feature importing another's storage. Done (ADR 0007): the compiler refuses the import (`internal/db`), a test refuses the write, and transactions travel in the context. | L | |
| 2.15 | **Feature flags**: evaluated per request and per job, by tenant and percentage. Done as the core's `flags` and `postgres/flagstore`, written here: Butter needs a boolean, a percentage and a list, which is less than OpenFeature's interface costs. | S | |

The auth battery packages for 2.3:

| Package | Holds |
|---|---|
| `auth` | `Principal`, `Authenticator` (bearer, API key, session tried in order), `Middleware`, `Require`, `SubjectFrom` |
| `auth/token` | Access tokens with a kind and `kid`; EdDSA or ES256 keys plus `/.well-known/jwks.json` (HS256 stays an option); a JWKS verifier for tokens from an IdP; opaque refresh tokens, stored hashed, rotated on use with reuse detection, behind a `RefreshStore` interface |
| `auth/password` | argon2id with the OWASP parameters, stored as a PHC string, `NeedsRehash`, the policy from D2 |
| `auth/oidc` | Login with go-oidc and x/oauth2, PKCE S256, state and nonce. Providers: any OIDC issuer, Google, Microsoft, and GitHub over OAuth2. Returns a verified `Identity`; accounts are never linked on an unverified email |

Later versions add passkeys (go-webauthn), TOTP, magic links and email verification (needs `mail`), and cookie sessions.

Because a battery never imports another, `auth` cannot ship its Postgres store. It defines the store interfaces, and `medusa gen auth` (6.1) writes the migrations, queries and store into the app.

### Phase 3: Starter kit and observability

From "a set of packages" to "an app in 30 lines of `main`".

| ID | Item | Size | Depends on |
|---|---|---|---|
| 3.1 | **Kit**: `medusa.New(...)` wires the slog logger, the HTTP server, health, metrics, the access log, recovery and shutdown by default, with options to replace each. Needs D4. | L | 2.2 |
| 3.2 | **Request-scoped logging**: a slog handler that adds `request_id` (and `trace_id`) to every line logged with the request's context. Done for `request_id` (`medusa.LogHandler`); `trace_id` comes with 3.3 | S | |
| 3.3 | **`otel` battery**: tracing for Gin, pgx, the queue and `httpclient`; exemplars on the Prometheus metrics. The request ID and the trace travel into jobs and outbound calls. Done as the `tracing` battery (requests, statements, jobs, outbound calls, log lines); exemplars on the metrics are not built. | L | 2.6 |
| 3.4 | **Admin listener**: pprof, `/metrics` and the probes on a separate port | M | 3.1 |
| 3.5 | **Error reporting**: panics and `server.internal` errors sent to a tracker (Sentry or any OTLP backend) with the request ID, from requests and from jobs. Done as hooks, with no vendor: `middleware.ReportErrors` and `queue.WithOnFinish`. | S | |

### Phase 4: More than one replica

| ID | Item | Size | Depends on |
|---|---|---|---|
| 4.1 | **Jobs that run once per cluster**: periodic jobs scheduled through the queue (2.4), so one replica claims each run. Done (`Worker.Schedule` for cron expressions, `Worker.Periodic` for intervals). | M | 2.4 |
| 4.2 | **Shared rate limits**: the limiter's counters in Redis. Done in the example app with the Redis backend of `imlargo/ratelimit`: replicas share demand, not a counter read on every request. | M | 2.5 |
| 4.3 | **SSE across replicas**: events published on one replica reach clients on every other, through Redis or Postgres `LISTEN/NOTIFY`. Done in the example app with the Redis Streams log of `imlargo/sse`. | L | 2.5 |
| 4.4 | **Readiness that does not take every replica out at once** on a database blip | S | |
| 4.5 | **Websockets reachable from any replica**: a connection registry in Redis, commands published to the replica that holds the socket, replies routed back, and a close with a reconnect hint on shutdown. The same routing serves SSE (4.3). | L | 2.5 |

### Phase 5: API contract features

| ID | Item | Size | Depends on |
|---|---|---|---|
| 5.1 | **Cursor pagination**: opaque cursors next to page/offset. Done in `api`: `Page`, `List`, `NewList`. | M | |
| 5.2 | **`Idempotency-Key`** for unsafe methods, results stored in Postgres first. Done: `middleware.Idempotency` in the core stores and replays the answer of a successful request, over a store interface; `postgres/idempotency` is the store. The header is documented with `api.Idempotent`. | L | |
| 5.3 | **Binding beyond the JSON body**: one typed input for path, query, header and body in the `Handle` adapters. Comes with 2.1, on Huma (D3). Done. | M | 2.1 |

### Phase 6: Tooling and adoption

| ID | Item | Size | Depends on |
|---|---|---|---|
| 6.1 | **CLI**: `medusa new` (a project from the app template), `medusa gen feature <name>` (feature files, migration, queries, route) and `medusa gen auth` (the auth store) | L | 3.1, battery APIs stable |
| 6.2 | **Docs site** for the core and the batteries, with the error catalog and a getting-started guide on the kit | M | 3.1 |
| 6.3 | **`v1.0.0`** of the core: the exported API frozen under semver | S | phases 0-3 used by a second app |

3.1, 3.4, 4.4, 4.5 and phase 6 are scheduled again in phases 10 and 12, with issues.

## Phases 7 to 13: gaps against the ecosystem

A second analysis (2026-12-01) compared Medusa with Go frameworks (go-zero, Kratos, GoFr, Goravel, Encore, River), frameworks in other languages (FastAPI, Django 6, Laravel 13, Rails 8.1, NestJS 12), specialist tools (Better Auth, Svix, Temporal, DBOS, Hatchet) and standards (OWASP ASVS 5.0, the OWASP API Top 10 2023, RFC 9700, RFC 8725). What Medusa already does at their level stays as it is: errors and RFC 9457, the transactional queue with leases, the outbox, stored idempotency, Standard Webhooks, feature ownership of tables, tracing, drained shutdown, `pgtest`, rotating refresh tokens and argon2id.

What it lacks falls in three groups: the full auth flow (reset, verification, OIDC, key rotation), multi-tenancy with real isolation, and data security (audit log, field encryption, erasure). Three risks are in the code today: the SSE stream takes the access token in the URL (7.4), access tokens are HS256 with no `kid` (8.2), and `httpclient` has no SSRF guard (7.5).

Priority uses the scale of the issues: P0 blocks production or is cheap and worth a lot, P1 is needed before real customers, P2 when the product grows, P3 when there is room. The order: phase 7 first; phases 8 and 10 after it; 9 after 8; 11 alongside 8 to 10; 12 last; 13 after 9.

### Phase 7: Cheap foundations

Small items that unblock the rest or close a risk in the code today.

| ID | Item | Size | Priority | Issue |
|---|---|---|---|---|
| 7.1 | **`postgres.AfterCommit`**: work that runs only after the outermost transaction commits, such as clearing a cache. Done (`postgres/v0.8.0`) | S | P0 | #88 |
| 7.2 | **Test fakes**: `mailtest`, `queuetest` (`Enqueued`, `RunNext`) and a fake transport for `httpclient`. Done (core `v0.8.0`, `postgres/v0.8.0`, `mail/v0.2.0`), with `eventstest` (`Published`, `Dispatch`) added: the app's own test SQL was for events | M | P0 | #89 |
| 7.3 | **Defaults per job kind**: attempts and timeout declared once, used by every enqueue. Done (ADR 0009, `postgres/v0.8.0`): a kind is a `queue.Kind[T]`, which also carries its queue and checks the payload's type | S | P0 | #90 |
| 7.4 | **Stream tickets**: a single-use ticket for SSE and websockets instead of `access_token` in the URL. Done (ADR 0010, `auth/v0.5.0`, `redis/v0.2.0`): `auth.Tickets`, `redis.OneTime`, `POST /v1/events/ticket` | S | P0 | #91 |
| 7.5 | **SSRF guard** in `httpclient`, checked in the dialer after DNS resolution. Done (core `v0.8.0`): `WithSSRFGuard`, `AllowNetworks`, `DenyNetworks`, `GuardedTransport`, `ErrAddressNotAllowed` | S | P1 | #92 |
| 7.6 | **OpenAPI diff in CI**: a breaking change to the contract fails the PR unless it is accepted. Done: `cmd/openapi`, the `api contract` job (oasdiff), the label `breaking-api` | S | P0 | #93 |
| 7.7 | **Migration lint** (squawk) and an expand and contract recipe. Done: the `migration lint` job, `.squawk.toml`, the recipe "Change a table the app is using" in AGENTS.md | S | P1 | #94 |
| 7.8 | **Compose for development**: Postgres, Redis, Mailpit and Jaeger with `make up`. Done | S | P0 | #95 |
| 7.9 | **Circuit breaker** in `httpclient`. Done (core `v0.8.0`): `WithBreaker`, `Breaker`, `BreakerState`, `ErrBreakerOpen` | S | P1 | #96 |

### Phase 8: Auth v1

The auth flow a SaaS needs before real users, and the rest of 2.3. D11 and D16 are decided.

| ID | Item | Size | Priority | Depends on | Issue |
|---|---|---|---|---|---|
| 8.1 | **Mail templates**: HTML and text with a layout, checked at load, previewed in development. Done: `mail.Template[T]`, `LoadTemplates`, `Templates.Preview`, and the app's `internal/mails` | M | P1 | D16 | #97 |
| 8.2 | **Asymmetric keys, `kid` and JWKS** (`auth/token` of 2.3); HS256 stays an option. Done (ADR 0011): `auth.NewJWTWithKeys`, `SigningKey`, `ParseKeys`, `JWT.JWKS`, `auth.Verifier`, and `JWT_PRIVATE_KEYS` in the app | M | P1 | D11 | #98 |
| 8.3 | **Password reset**: hashed single-use token, every session revoked on use, the same answer whether the email exists or not. Done: `auth.OneTimeTokens`, and the app's `POST /v1/auth/password/forgot` and `/reset` | M | P0 | 8.1 | #99 |
| 8.4 | **Email verification**, and routes that can require it. Done: `users.email_verified_at`, `POST /v1/auth/email/verify` and `/verification`, and the `verified` route group | M | P0 | 8.1 | #100 |
| 8.5 | **Change password or email** with re-authentication (ASVS 7.5.1). Done: `POST /v1/auth/password/change`, `/email/change` and `/email/change/confirm`, `users.pending_email`, `auth.OneTimeTokens.Void` | S | P1 | 8.4 | #101 |
| 8.6 | **Sessions**: list them, sign out one, sign out all others. Done: `auth.Refresher.Start`/`Renew`, `auth.WithSession`, `Principal.Session`, and the app's `/v1/auth/sessions` | S | P1 | | #102 |
| 8.7 | **Login limited per account**, not only per IP. Done: `app/internal/throttle`, a wait that doubles after 5 failed sign-ins of an email, up to 15 minutes. It bounds the guesses at one account. A client that signed in before holds a device token and is counted apart, so those guesses do not keep the owner out (ADR 0019) | S | P1 | | #103, #158 |
| 8.8 | **OIDC login** (`auth/oidc` of 2.3): PKCE, state and nonce; links only verified emails; the callback hands the frontend a single-use code it exchanges for tokens. Done (ADR 0012): the `auth/oidc` module (any issuer, Google, Microsoft, GitHub) with `oidctest`, and in the app `identities`, the `/v1/auth/providers` routes and the link from a signed-in account. Not built: listing and removing the providers of an account | L | P0 | | #104 |
| 8.9 | **`medusa gen auth`**: the auth tables, queries and stores written into the app. Done: the `cmd/medusa` module; it writes the app's `session`, `token` and `identity` features, kept equal to them by a test, and never writes over a file | M | P1 | 8.3-8.8 | #105 |
| 8.10 | ~~Cookie sessions and CSRF~~. Not built: D10 chose bearer tokens | | | D10 | #106 (closed) |

### Phase 9: Tenancy and data security

D12 and D13 are decided.

| ID | Item | Size | Priority | Depends on | Issue |
|---|---|---|---|---|---|
| 9.1 | **Organizations, memberships and roles**. Done (ADR 0020): the app's `org` feature. A request acts in the organization its path names, the membership is read at each request and fills the tenant and the permissions of the `Principal`. The block for `medusa gen` is #184 | L | P0 | D12 | #107 |
| 9.2 | **Invitations**. Done (ADR 0021): an address is invited with a role, the link is mailed from a job and works once, accepting needs the account of that address, declining only the link; `org.invitation_accepted` | M | P1 | 9.1 | #108 |
| 9.3 | **BOLA check**. Done: `TestQueriesOnTenantDataFilterByOrganization` fails CI on a query that reads, updates or deletes a table with an `organization_id` without comparing it with a parameter; the organization comes from `org.Entered` | M | P0 | 9.1 | #109 |
| 9.4 | **Permissions**. Done (ADR 0022): `Principal.Permissions`, filled per request from the role the app reads, `auth.RequirePermission` and `api.Permissions` at a route, `auth.Can` inside one; scopes stay what the credential allows | M | P1 | 9.1 | #110 |
| 9.5 | **Row Level Security** as a second line: `postgres.WithTenant` and a policy recipe | M | P2 | D12, 9.3 | #111 |
| 9.6 | **Audit log**: `postgres/audit`, written in the change's transaction, insert only | M | P1 | D13 | #112 |
| 9.7 | **Field encryption**: AES-GCM with versioned keys for third-party tokens and personal data | M | P1 | | #113 |
| 9.8 | **Export and erasure** of a user's data through an event each feature handles | M | P2 | | #114 |

### Phase 10: Operations and realtime

D14 and D15 are decided.

| ID | Item | Size | Priority | Depends on | Issue |
|---|---|---|---|---|---|
| 10.1 | **Websockets across replicas** (4.5). Done (ADR 0013, `ws/v0.1.0`, `redis/v0.3.0`): the `ws` battery (`Hub`, `Serve`, `Send`, `Request`, `Disconnect`, `Drain`, `Backplane`) and `redis.Backplane`; the app's `device` feature is its caller. The Postgres backplane, for a deployment without Redis, is `postgres/backplane` (ADR 0018, `postgres/v0.10.0`), and its tickets are `postgres/onetime` (#178, `postgres/v0.10.0`) | L | P0 | D15, 7.4 | #77 |
| 10.2 | **Queue admin** on `WORKER_PORT`: failed jobs, depth, retry, cancel. Done (ADR 0014, `postgres/v0.9.0`): `postgres/queue/queueadmin` | M | P1 | | #115 |
| 10.3 | **Job steps**: a retried job skips the steps it already finished. Done (ADR 0015, `postgres/v0.9.0`): `queue.Step`, `queue.StepValue`, `Client.RetryFromStart` | M | P1 | D14 | #116 |
| 10.4 | **Concurrency per key**, for providers with quotas. Done (ADR 0016, `postgres/v0.9.0`): `queue.ConcurrencyKey`, `Kind.Concurrency` | M | P2 | | #117 |
| 10.5 | **`LISTEN/NOTIFY`** to wake workers, polling as fallback. Done (ADR 0017, `postgres/v0.9.0`): `postgres.Listener`, `postgres.Notify`, `queue.WithNotifyConnect`, `queue.WithoutNotify` | M | P2 | | #118 |
| 10.6 | **Dashboards and alerts** for HTTP and jobs. Done: `ops/` and [operations.md](operations.md) | S | P1 | | #119 |
| 10.7 | **Readiness that tolerates a blip** (4.4) and an **admin listener** (3.4). Done (core `v0.9.0`): `health.WithGrace`, the `admin` package; `ADMIN_PORT` in the app | M | P2 | | #120 |
| 10.8 | **Cron names and time zones**. Done (`postgres/v0.9.0`): `@daily` and its like, `mon-fri`, `queue.TimeZone` | S | P2 | | #121 |

### Phase 11: A mature API contract

Can run alongside phases 8 to 10.

| ID | Item | Size | Priority | Depends on | Issue |
|---|---|---|---|---|---|
| 11.1 | **Long-running operations**: 202 with `Location` and a status resource | M | P1 | | #122 |
| 11.2 | **`ETag` and `If-Match`** against lost updates | M | P2 | | #123 |
| 11.3 | **Deprecation**: `api.Deprecated(sunset)` with the `Deprecation` and `Sunset` headers | S | P2 | | #124 |
| 11.4 | **Filters and sort** with an allow list in `api` | M | P2 | | #125 |
| 11.5 | **A typed TypeScript client** from the document | S | P1 | 7.6 | #126 |
| 11.6 | **Retire `medusa.Handle`** and its envelope | M | P2 | | #127 |
| 11.7 | **Outbound webhooks as a product**, as SaaS developer platforms offer them: endpoints per customer, event catalog, delivery log, retries over days, auto-disable, replay. Butter needs it (2026-12-01) | L | P1 | 7.5, 9.1 | #128 |

### Phase 12: Adoption

Item 3.1 and phase 6, now with issues.

| ID | Item | Size | Priority | Depends on | Issue |
|---|---|---|---|---|---|
| 12.1 | **Kit** `medusa.New(...)` (3.1) | L | P1 | D4 | #129 |
| 12.2 | **CLI**: `medusa new` and `medusa gen feature` (6.1) | L | P1 | 8.9 | #130 |
| 12.3 | **Docs site** (6.2) | M | P2 | 12.1 | #131 |
| 12.4 | **A second app, then `v1.0.0`** (6.3) | S | P1 | | #132 |

### Phase 13: Auth v2

After phase 9.

| ID | Item | Size | Priority | Issue |
|---|---|---|---|---|
| 13.1 | **TOTP and recovery codes** | M | P1 | #133 |
| 13.2 | **Passkeys** on go-webauthn | M | P2 | #134 |
| 13.3 | **Magic links and email codes** | M | P2 | #135 |
| 13.4 | **Security notices** by mail | S | P2 | #136 |
| 13.5 | **API keys managed by the app's users** | M | P2 | #137 |

### Not scheduled

Gaps from the same analysis with no phase yet. They get an issue when a consumer needs them.

| Gap | Priority |
|---|---|
| Upload validation by real type, size and dimensions; a presign, confirm and validate flow | P2 |
| Field-level authorization: what each role sees of a resource (API3) | P2 |
| Event payload versioning | P2 |
| `pgtest` starting its own Postgres (the rest of 2.8) | P2 |
| Mail over HTTP APIs (SES, Resend, Postmark); a retry budget in `httpclient` | P2 |
| A deploy guide: Kubernetes or Kamal, migrations as a job | P2 |
| HSTS in `SecureHeaders`; signed images and an SBOM | P3 |
| The IETF `RateLimit` headers; expand and field selection | P3 |
| A HIBP adapter for `password.WithBreachCheck`; audited impersonation | P3 |
| Job priority; batches and chains of jobs | P3 |
| Presence on websockets; multichannel notifications | P3 |
| Seeds and demo data; read replicas; audit columns | P3 |
| Storage on GCS or Azure; secrets read from `_FILE` paths; exemplars and OTel profiles | P3 |

### What Medusa does not copy

| From | What | Why not |
|---|---|---|
| Encore | Infrastructure declared through its compiler | You cannot build without their toolchain |
| go-zero | `.api` DSL and generated code | A second language that drifts from the Go code |
| Goravel | Facades and a service container | Global state that hides dependencies |
| Fiber | fasthttp | Leaves the net/http ecosystem |
| Kratos | Protobuf first | protoc for a REST-only API |
| GoFrame | One module with everything | The opposite of opt-in batteries |
| Wire, fx | Dependency injection | Wire is archived; fx hides the wiring. `container.go` stays explicit |
| FastAPI | In-process background tasks | Work is lost on a crash; use `queue` or `job` |
| | i18n, admin panels, multi-tenancy as batteries | Error codes already work as translation keys; the rest are recipes until two apps need the same code |
| | An OAuth2 or OIDC server | A large surface (RFC 9700, ASVS V10); SSO and shared logins use an IdP (2.3) |
| Temporal, DBOS | A workflow engine with DAGs written here | Adopt one if flows with branches appear (D14) |
| Stripe | Date-based API versioning | Pays off only with thousands of outside integrators |
| Laravel 13 | An AI SDK | Belongs in the app |
| Cashier | Billing or search as batteries | Product code; recipes at most |

## Decisions needed

These are imlargo's to make. Each blocks the item next to it, and nothing else.

| ID | Decision | Recommendation | Blocks |
|---|---|---|---|
| D1 | Refresh tokens: format, rotation, revocation, lifetime | Decided (2026-11-27): opaque, stored hashed, rotated on every use, the whole family revoked when an old one comes back | 1.1, 2.3 |
| D2 | Password policy | Decided (2026-11-28): argon2id, at least 12 characters, at most 128, no composition rules; a breached-password list is a hook the application can connect | 1.2, 2.3 |
| D3 | OpenAPI: Huma, oapi-codegen or swag v2 | Decided (2026-11-27): Huma through `humagin`, behind the `api` battery | 2.1, 5.3 |
| D4 | Where the kit lives: the core module, or its own module (#80) | Decided (2026-12-03): its own module (`kit`), so the core stays a library | 3.1, 12.1 |
| D10 | How the web frontend authenticates: bearer tokens, cookies or a BFF (#81) | Decided (2026-12-01): JWT bearer tokens for every client, browser included. No cookie sessions, so no CSRF layer (8.10 and the cookie part of 1.8 are dropped) | 8.8, 8.10 |
| D11 | Access token signing: EdDSA or ES256 (#82) | Decided (2026-12-03): EdDSA; ES256 only if an outside verifier lacks it. HS256 stays an option | 8.2 |
| D12 | Tenant isolation: in the app only, or also Row Level Security (#83) | Decided (2026-12-03): the app always, plus RLS on tables with customer data | 9.1, 9.5 |
| D13 | A hash chain on the audit log (#84) | Decided (2026-12-03): an insert-only table now; the chain when a customer or SOC 2 asks | 9.6 |
| D14 | Job steps written here, or DBOS or Hatchet (#85) | Decided (2026-12-03): `queue.Step`, written here; DBOS is looked at again when a flow needs branches | 10.3 |
| D15 | The websocket backplane: Redis or Postgres (#86) | Decided (2026-12-03): Redis, with `LISTEN/NOTIFY` as the mode without Redis | 10.1 |
| D16 | The mail template engine (#87) | Decided (2026-12-03): `html/template` with a layout, no JavaScript toolchain | 8.1 |
| D5 | Is the app deployed with real clients? | Decided: no. The app is the example built on Medusa, never deployed | 0.5 |
| D6 | Auth scope: which logins Medusa ships (password, OIDC providers, passkeys) and when an app must use an external IdP instead | Decided (2026-11-27): password and OIDC in v1, passkeys next; IdP for SSO and shared logins | 2.3 |
| D8 | Do routes on the `api` battery keep the `{success, message, data}` envelope? | Decided (2026-11-28): no. A route answers with the resource; the status code says how it went; a list answers `{items, next_cursor}` | 2.1 |
| D9 | OpenTelemetry as a dependency of an `otel` battery | Decided (2026-11-28): yes, after 2.1 | 3.3 |
| D7 | The `queue` battery: River (MPL-2.0, Postgres only), or written here on `SKIP LOCKED` with leases | Decided (2026-11-27): written here, with the lease-token semantics Butter's two implementations already run (its ADR 0004). No new dependency | 2.4, 2.13, 4.1 |

## How the work runs

- **One issue per item**, titled with its ID, holding the acceptance criteria. One milestone per phase. Decisions are issues too, assigned to imlargo.
- **One branch and one PR per item**, merged when CI is green.
- **Done means**:
  - tests next to the code;
  - CI green;
  - docs updated in the same PR (`AGENTS.md` for rules and recipes, `architecture.md` for runtime behavior, an ADR for a decision with alternatives);
  - a `CHANGELOG.md` entry for any module whose API changes.
- **Batteries are built against a consumer**: each lands together with the app using it. No exported API without a caller.
- **Versioning**: semver per module. While a module is `v0`, a breaking change bumps its minor version and the changelog says how to migrate.
- **Local checks stay light** on this machine: `go vet` and `go test` on the touched package, one at a time. The full matrix runs in CI.
- **Order**: the table under "First consumer" decides what comes next. Within it, phases still hold: 3 needs 2.2, and 6 comes last. After it, phases 7 to 13 in the order their section gives, one milestone each.
