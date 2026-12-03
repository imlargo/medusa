# AGENTS.md

How to work in this repository. Read it before changing anything. Product context and status live in [context.md](context.md), what comes next in [docs/roadmap.md](docs/roadmap.md), how the system behaves at runtime in [docs/architecture.md](docs/architecture.md), the dashboards and alerts in [docs/operations.md](docs/operations.md), and the reasoning behind the layout in [docs/adr/](docs/adr/) (0001: Medusa apart from the app, 0002: batteries as optional modules, 0003: application errors and business rules, 0004: the job queue on Postgres, 0005: the caller as a Principal in the context, 0006: events as an outbox on the job queue, 0007: each feature owns its tables, 0008: the API contract on Huma, 0009: a job kind as a typed value, 0010: a single-use ticket opens a stream, 0011: key pairs sign the access tokens, 0012: sign-in at an identity provider ends with a code, 0013: a hub holds the websockets of its replica, 0014: the queue admin is a handler behind a token, 0015: a job records the steps it finished, 0016: a job with a concurrency key is admitted under a lock, 0017: an enqueue notifies the workers and the poll stays, 0018: a websocket backplane on Postgres, 0019: a client that signed in is counted apart, 0020: a request names its organization, 0021: an invitation is answered with the link mailed to its address, 0022: what a role allows is a permission).

## The mental model

There are two things in this repo, Medusa and an app built on it, and the whole layout follows from keeping them apart. Medusa itself has two layers: a core and optional batteries.

| | Medusa core | Medusa batteries | The app |
|---|---|---|---|
| What | A toolkit for HTTP APIs on Gin | Ready-made pieces most APIs need, opt-in | One concrete API built on Medusa |
| Where | Repository root (`/`) | `api/`, `auth/`, `auth/oidc/`, `env/`, `mail/`, `postgres/`, `redis/`, `storage/`, `tracing/`, `ws/` | `app/` |
| Module | `github.com/imlargo/medusa` | `github.com/imlargo/medusa/<battery>`, one each | `github.com/imlargo/medusa/app` |
| Knows about | HTTP, errors, lifecycle, health, metrics | One integration each (Huma, golang-jwt, go-oidc, godotenv, go-mail, pgx + goose, go-redis, the AWS SDK, OpenTelemetry, coder/websocket) | Users, its schema, Redis, config, routes |
| Imports | Never a battery or the app | The core at most, never the app | Medusa, through its public packages only |

The direction is one way: **app -> batteries -> core**. If a change to Medusa needs an app type, the change belongs in the app.

`go.work` at the root ties every module to this checkout. `app/go.mod` also `replace`s the Medusa modules with their local paths, so the example always builds against this checkout. A battery requires the released core (`auth` requires `github.com/imlargo/medusa v0.1.0`), so CI checks it the way a consumer gets it: a battery that needs an unreleased core change waits for the core's release.

## Where does my code go?

| I want to... | Put it in |
|---|---|
| Add an endpoint, a business rule, a table, a query | The app, in the feature's package (see the recipes below) |
| Change config or environment variables | `app/internal/config` (+ `app/.env.example`); how variables are read is Medusa's `env` |
| Change how tokens are signed, parsed or required | Medusa: `auth/` |
| Change how a sign-in at an identity provider runs or is verified | Medusa: `auth/oidc/` |
| Change which providers there are, or who a provider account signs in to | `newSignInProviders` in `container.go`; `account/identities.go` |
| Change which keys sign the access tokens | `JWT_PRIVATE_KEYS` and `JWT_SECRET`, read in `newJWT` in `app/cmd/api/bootstrap/container.go` |
| Change registration, login or token expiry | `app/internal/account` |
| Change what a role may do in an organization, or the rules on its members | `app/internal/org`: `Role.Permissions` for what is checked at a route, the `Service` for what needs the stored roles |
| Change how routes or middleware are wired | `app/cmd/api/bootstrap/routes.go` |
| Change how routes are bound, validated or documented | Medusa: `api/` |
| Change how websockets are held, drained or reached from another replica | Medusa: `ws/`; what the replicas share is `redis.Backplane`, or `postgres/backplane` without Redis |
| Add a dependency to the running app (a client, a pool) | `app/cmd/api/bootstrap/container.go` |
| Serve something for operators and not for clients (a profile, a debug page) | The admin listener: `newAdmin` in `app/cmd/api/bootstrap/app.go` for the API (`ADMIN_PORT`), `workerAdmin` in `worker.go` for the worker. Never a route of the API |
| Change the error model or how errors are rendered | Medusa: `apperr/`, `httperr/`, `response.go` |
| Change the pool, migrations runner or test databases | Medusa: `postgres/` |
| Add a generic middleware or helper any API could use | Medusa, if it passes the checklist below |

When in doubt, put it in the app. Moving code into Medusa later is easy; taking an API out of a library is not.

### Medusa map

Core:

| Package | Holds |
|---|---|
| `medusa` (root) | `Context`, `Handle`/`HandleCreate`/`HandleUpdate`/`HandleGet`/`HandleDelete`, response writers, `RequestIDKey`, `RequestIDFrom(ctx)`, `LogHandler`, the request errors (`ErrValidation`, `ErrMissingCredentials`...) |
| `apperr` | `Error`, `Kind`, declaring constructors (`NotFound`, `Conflict`, `FailedPrecondition`, `ResourceExhausted`...), `From`, `Declared` (every declared error, for the catalog) |
| `httperr` | `Status(kind)`, `Problem` (RFC 9457), `NewProblem`, `Write` for plain net/http |
| `middleware` | `RequestID`, `SecureHeaders`, `ReportErrors`, `Recover`, `Timeout`, `CORS`, `BodyLimit`, `Metrics`, `RateLimit`, `Idempotency`, `APIKey`, `BearerAPIKey` |
| `health` | `New(timeout, WithGrace(d))` (a check may fail for `d` before the instance is unready), `Service.Register(name, fn)`, `Service.Drain(ctx, delay)`, `Handler.Live`, `Handler.Ready` |
| `admin` | `New(logger, opts...)`: a mux for a private listener, with `/health`, and `/ready` (`WithHealth`), `/metrics` (`WithMetrics`) and the profiler (`WithPprof`, on `runtime/pprof`: nothing lands on `http.DefaultServeMux`). No credential: the port is the boundary |
| `httpserver` | `New(handler, logger, opts...)`: serves any `http.Handler` with graceful shutdown |
| `job` | `Every(name, interval, fn, opts...)`: periodic background work, run and stopped by `lifecycle` |
| `lifecycle` | `New(opts...).Run(ctx)`: runs servers and hooks, stops on SIGINT/SIGTERM |
| `metrics` | `NewHTTP(registry)`: Prometheus request metrics; `NewJobs(registry, stats)`: job wait, duration, outcomes and queue depth |
| `flags` | Feature flags: `New(loader)`, `Enabled(ctx, name, key)`, on for everyone, a stable percentage or a list of keys; refreshed in the background, last values kept if the loader fails |
| `webhook` | Standard Webhooks: `NewSigner` (`Headers`, `NewRequest`), `NewVerifier` (`Verify`, secrets for rotation, tolerance); `HMAC` for a provider's own header scheme |
| `httpclient` | `New(opts...)`, `Do`, `JSON`: outbound calls with a timeout, a body cap, safe retries, the request ID sent along; `StatusError`, `ErrUnavailable`; `WithSSRFGuard(AllowNetworks(...), DenyNetworks(...))` and `GuardedTransport` for URLs someone else chose (`ErrAddressNotAllowed`); `WithBreaker(Breaker{...})`: after failures in a row calls fail at once (`ErrBreakerOpen` under `ErrUnavailable`) until a probe succeeds |
| `httpclient/httpclienttest` | `New(t)`: a transport for tests that answers by method and path (`Respond`) and keeps the requests (`Requests`); a call nothing was set for fails the test |

Batteries:

| Module | Holds |
|---|---|
| `postgres` | `Open(ctx, url, logger, opts...)`, `Migrate(ctx, url, migrations, logger)`, `Conn`, `Transact`, `ConnFrom`, `AfterCommit`, `IsNoRows`, `IsUniqueViolation`; `Notify(ctx, conn, channel, payload)` and `NewListener(pool, logger)` (`Handle(channel, fn)`, `WithOnListening`, a `lifecycle.Server`): `LISTEN/NOTIFY` on a connection of its own that reconnects, for what can be lost |
| `postgres/pgtest` | `New(t, migrations)`: a fresh database per test, cloned from a template migrated once per set of migrations |
| `postgres/events` | A fact to several consumers, on the queue: `PublishTx`, `NewSubscribers`, `Subscribe` (one job per subscriber, retried on its own), `Attach(worker)` |
| `postgres/events/eventstest` | `Published[T](t, conn, name)`: the events published and not yet delivered; `Dispatch(t, worker)`: hands the next one to its subscribers |
| `postgres/flagstore` | Feature flags in a table: `Install`, `New(conn)`, `Load`, `Set`, `Delete`. The loader of the core's `flags` |
| `postgres/backplane` | The `ws.Backplane` of a deployment without Redis: `Install`, `New(pool, logger, name)`, `WithConnect`. Claims in a table, messages by `LISTEN/NOTIFY`; for hundreds of sockets, not more |
| `postgres/idempotency` | The store of `middleware.Idempotency`: `Install`, `New(pool)`, `Purge` |
| `postgres/onetime` | Values read once, known to every replica without Redis: `Install`, `New(conn, prefix)` (`Put`, `Take`: an `auth.TicketStore`), `Purge(ctx, conn)`, from a periodic job. Kept under the hash of their key |
| `postgres/queue` | Jobs on Postgres: `Install`, `New(conn)`, `Enqueue`/`EnqueueTx`, `Cancel`, `Worker(logger, queues)`, `Kind[T]` (a kind declared once: `Enqueue`, `EnqueueTx`, `Register`, `Handle`, `Schedule`, `Periodic`), `Register`, `Schedule` (cron), `Periodic`, `WithOnGiveUp`, `HoldsLease`, `Step` and `StepValue` (a part of a handler that a retried job does not repeat), `Status`, `Stats`, `KindStats`, `Failed`, `Active`, `Retry`, `RetryFromStart`, `CancelJob`, `ConcurrencyKey(key, n)` and `Kind.Concurrency` (at most `n` jobs that share a key run at once, on every worker) |
| `postgres/queue/queueadmin` | The queue over HTTP for an operator: `New(jobs, logger, token)` is an `http.Handler` with the depth per queue and kind, the failed jobs, the jobs that wait or run, retry and cancel, as JSON behind a bearer token, and a page that calls it; `WithoutPayloads()` |
| `postgres/queue/queuetest` | `Enqueued[T](t, conn, kind)`: the payloads of the waiting jobs of a kind; `RunNext(t, worker, kind)`: runs the next one through its handler, in the test's goroutine |
| `auth` | `Principal` in the context: `Middleware(authenticators...)`, `Enrich`, `Require(scopes...)` for what the credential allows, `RequirePermission(permissions...)` and `Can(ctx, permission)` for what the role allows (`Principal.Permissions`, filled by `Enrich`), `PrincipalFrom(ctx)`, `SubjectFrom[S](ctx)`; authenticators `NewJWT[S]` (`Sign`, `Parse`, `WithScopes`, `WithTenant`; HS256 with a secret), `NewJWTWithKeys[S](keys)` (EdDSA with key pairs: the first signs, all verify; `ParseKeys(pem)`, `Ed25519Key`, `SecretKey`, `JWKS()` for `/.well-known/jwks.json`), `NewVerifier[S](jwksURL, issuer)` for tokens another service or an identity provider signs (`WithAudience`, `WithAlgorithms`, `WithClockSkew`; 503 `auth.key_set_unavailable` until it has the keys; `ForAudience` when signing) and `APIKeys(lookup)` (`X-API-Key`, and a bearer token with `AsBearer(prefix)`); `NewRefresher(store, ttl)` for opaque refresh tokens that rotate (`Start`, `Renew`, `Revoke`; a `Grant` names its session, which `WithSession` puts in the access token and `Principal.Session` reads back) over a `RefreshStore` the app implements; `NewTickets(store, purpose, ttl)` for single-use tickets that open a stream or a websocket where no header can be sent (`Issue`, `Redeem`, an `Authenticator` on `?ticket=`), over a `TicketStore`: `NewMemoryTicketStore` for one replica, the `redis` battery's `OneTime` or `postgres/onetime` for several; `NewOneTimeTokens(store, purpose, ttl)` for the token of a mailed link, such as a password reset (`Issue`, `Redeem`, once; `Void`), over a `OneTimeTokenStore` the app implements on its database |
| `auth/oidc` | Sign-in at an identity provider, its own module: `New(name, issuer, cfg)` for any OpenID Connect issuer, `Google`, `Microsoft(tenant, cfg)`, `GitHub` (OAuth2); `Provider.Begin(ctx)` returns the URL to send the browser to and a `Flow` to keep, `Finish(ctx, flow, query)` returns the `Identity` (provider, subject, email, `EmailVerified`, name) after PKCE, state, nonce and the ID token are checked. Building a provider calls nobody. Errors `oidc.invalid_callback`, `oidc.sign_in_refused`, `oidc.sign_in_failed`, `oidc.provider_unavailable` |
| `auth/oidc/oidctest` | `New(t)`: an OpenID Connect issuer on a local server; `SignIn(redirectURL, user)` and `Decline(redirectURL)` play the user |
| `auth/password` | `New()`: `Hash` (argon2id, refuses what the policy rejects), `Verify` (also bcrypt, reports when to rehash), `Check`; errors `password.too_short`, `password.too_long`, `password.breached` |
| `storage` | S3/R2 object storage: `NewFileStorage`, upload (sized, stream, presigned PUT), download, `Head`, `Copy`, `List`, bulk delete, key validation |
| `api` | The API contract on Huma: `New`, `Group` (`Secured`, `Tags`), `Get`/`Post`/`Put`/`Patch`/`Delete` for `func(ctx, *In) (*Resource, error)`, `Errors`, `Status`, `Scopes`, `Permissions`, `Empty`, `Optional[T]`, `Page`/`List[T]`/`NewList`, `Document`, `Request` |
| `tracing` | OpenTelemetry: `Setup`, `Middleware` (requests), `Transport` (outbound calls), `QueryObserver` (statements), `Inject`/`StartJob`/`EndJob` (jobs), `LogHandler` (`trace_id` on log lines) |
| `redis` | `Open(ctx, url)` (a go-redis client), `Check` (health), `NewCache[T]` (`Get`, `Set`, `Delete`, `Remember`), `Publish`/`Subscribe` between replicas, `NewOneTime` (`Put`, `Take`: a value read once, known to every replica), `NewBackplane` (who holds each websocket, and a channel to each replica: the `ws.Backplane` of several replicas) |
| `redis/redistest` | `New(t)`, `Prefix(t)`: a client and a key prefix per test on `TEST_REDIS_URL` |
| `ws` | Websockets every replica can reach: `NewHub(logger, opts...)` (`WithBackplane`, `WithOrigins`, `WithPingInterval`, `WithReadLimit`, `WithRequestTimeout`); `Hub.Serve(w, r, key, handle)` upgrades and runs the reading loop, one connection per key (a newer one closes the older with `StatusReplaced`); `Hub.Send`, `Hub.Request` (the reply is what the loop passes to `Conn.Resolve(id, reply)`), `Hub.Connected`, `Hub.Disconnect`, `Hub.Len`; `Hub.Drain` closes with 1012 before the server stops, and cuts what does not answer by its deadline; a `lifecycle.Server` (`Listening` once it hears the other replicas); `Backplane`, the interface the `redis` battery implements, and `postgres/backplane` for a deployment without Redis; errors `ws.not_connected`, `ws.no_reply`, `ws.unavailable`, `ws.draining` |
| `ws/wstest` | `NewBackplane()`: a backplane in memory, so several hubs in one test reach each other as replicas do |
| `mail` | `Message`, `Sender`, `NewSMTP(url)` (`smtp://`, `smtps://`), `NewLog(logger)` for development, `IsPermanent(err)`; templates: `Template[T]{Name, Sample}` (`Render(set, data)` returns a `Message`), `LoadTemplates(fsys, declared)` (HTML and text with a layout, each rendered with its sample at load), `WithFuncs`, `Templates.Preview()` for development |
| `mail/mailtest` | `Sender`: a `mail.Sender` for tests that keeps the messages (`Sent().To(addr).Subject(s)`), refuses what a real one refuses, and fails on demand (`FailWith`) |
| `env` | `LoadDotEnv()`, `New()`: typed getters (`Required`, `Int`, `Duration`, `List`...) that collect every problem into `Err()` |

The command, `cmd/medusa` (`github.com/imlargo/medusa/cmd/medusa`, standard library only): `medusa gen auth [-dir path]` writes the app's `session`, `token` and `identity` features into another application, with its module path and migrations stamped with the current time. It only creates files. See "Change the auth storage".

### App map

```
app/
  cmd/api/main.go               entry point, calls bootstrap
  cmd/api/bootstrap/            wiring: container.go (dependencies), routes.go (every route), app.go
  cmd/migrate/                  applies migrations, installs the job queue, the idempotency store, the websocket backplane and the one-time store; its own deploy step
  cmd/worker/                   runs queued jobs; wired in bootstrap/worker.go
  cmd/openapi/                  prints the OpenAPI document, built from the routes with nothing running
  internal/config/              loads and validates env vars
  internal/database/migrations/ the one migration history, assembled from every feature's (migrations.FS)
  internal/user/                feature, owns users: User, NormalizeEmail, errors, Repository
  internal/account/             feature: register, login, refresh, logout, sessions, password reset, email verification, change of password and of address, sign-in at identity providers (ProviderHandler), me (Service, Handler, errors, jobs and events)
  internal/session/             feature, owns refresh_tokens: Session, Repository (the auth.RefreshStore of the app, and the list of a user's sessions)
  internal/identity/            feature, owns identities: which provider accounts sign in to which user (Repository)
  internal/throttle/            feature, owns login_attempts and login_devices: Throttle (Attempt, Reauth, Succeeded, Remember, Forget, Moved, Recovered), the wait of an account after failed sign-ins, counted apart for a client that signed in before
  internal/token/               feature, owns one_time_tokens: Repository, the auth.OneTimeTokenStore of the app
  internal/org/                 feature, owns organizations, memberships and invitations: the tenants, who belongs to each and with which role, and who was asked to join (Service, Handler, jobs and events; Handler.Enter puts the organization of the path in the Principal)
  internal/events/              feature: SSE stream and publish (Handler, errors)
  internal/device/              feature: the websocket of a user's device, and commands sent to it from any replica (Handler, errors)
  internal/mails/               every message the app sends: its template (templates/*.txt, *.html), its data type and the layout. Imports no feature
  internal/store/               what features share about the database: WithTx, Enqueue, Publish. Imports no feature
  sqlc.yaml                     one block per feature that owns tables
  api/errors.md                 GENERATED by TestErrorCatalog: every error code the API answers with
```

Code is grouped by feature, not by layer. Inside a feature a request flows handler -> service -> repository -> sqlc -> Postgres, and the feature's errors flow back up unchanged until `medusa.WriteError` renders them.

A feature package holds, as files:

| File | Holds |
|---|---|
| `<feature>.go` | The domain types and the rules on them (`user.NormalizeEmail`) |
| `errors.go` | Every error the feature can return, declared with `apperr` |
| `repository.go` | Storage: sqlc rows to domain types, driver errors to the feature's errors |
| `migrations/*.sql`, `migrations.go` | The tables the feature owns, and the `Migrations` embed that puts them in the history |
| `queries/*.sql` | Its sqlc queries |
| `internal/db/` | GENERATED by `make sqlc` from the two above. Only this feature can import it |
| `service.go` | Use cases: rules that need storage or other features |
| `handler.go` | Input types (where each value comes from and what is valid, as tags) and handler methods |

Only the files the feature needs exist: `user` has no service or handler, `events` no repository.

**A table has one owner, the feature whose migrations create it, and only the owner writes it** (ADR 0007). Another feature that needs the data changed calls the owner's Go API or reacts to its events. One that needs to read it, or to reference it with a foreign key, lists the owner's migrations in its own `schema` in `sqlc.yaml`. CI fails on a query that writes a table of another feature.

## Recipes

### Add an endpoint

1. In the feature's package (a new `app/internal/<feature>` if none fits), in `handler.go`, the input type. Its tags say where each value comes from and what is valid (ADR 0008):
   ```go
   type UpdateInput struct {
       ID   int64 `path:"id" minimum:"1"`
       Body struct {
           Name string `json:"name" minLength:"1" maxLength:"80"`
       }
   }
   ```
   `path`, `query` and `header` go on fields; the JSON body is the field `Body`. A body field the type does not have is refused.
2. The logic as a method on the feature's `Service`. Business rules return the feature's declared errors (next recipe); any other error becomes a 500.
3. A handler method `func(ctx context.Context, in *UpdateInput) (*Thing, error)` that returns the resource itself. For no body, return `*api.Empty`. Read the signed-in user with `auth.SubjectFrom[int64](ctx)`.
4. A new service or handler is constructed in `buildServices` / `buildHandlers` in `container.go`.
5. The route in `routes.go`, with the errors it can answer: `api.Patch(g.protected, "/things/{id}", h.Update, api.Errors(thing.ErrNotFound))`. Use `g.protected` when it needs a logged-in user, `g.verified` when that user's email must be verified too, `g.sensitive` when the body carries a password, `g.tenant` when it acts in an organization (see "Add a route that acts in an organization"). `api.Status(http.StatusCreated)` for a route that creates, `api.Scopes(auth.Require, "things:write")` for a scope.

The route is in the OpenAPI document as soon as it is registered: there is nothing to generate. Other cases:

| Need | Use |
|---|---|
| A partial update, where "not sent" differs from null | `api.Optional[T]` fields, tagged `json:"x,omitzero"` |
| A list | Embed `api.Page` in the input, return `*api.List[T]` built with `api.NewList` |
| A redirect or a response header | An output struct with `Status int` or `header:"..."` fields |
| The exact bytes of the body (a signed webhook) | `RawBody []byte` in the input, and `api.Request(ctx)` for the headers |
| A stream or a websocket | A Gin handler on `g.public.Router()`, listed with `api.Document` |
| A page a browser navigates to and that answers with a redirect | The same, with `api.Status(http.StatusFound)` in its `api.Document` (see `account/providers.go`) |
| A stream or a websocket a browser opens | The same, authenticated with a ticket: the client gets one from a protected route (`tickets.Issue`) and connects with `?ticket=` (`tickets.Authenticate`). One `auth.Tickets` per kind of connection, on the route that opens it and no other. Never a token in the URL (see `events/handler.go`) |
| A websocket the API writes to | `hub.Serve(c.Writer, c.Request, key, loop)` in that Gin handler, after the ticket is checked; `hub.Send` or `hub.Request` with the key from any replica, and `conn.Resolve(id, reply)` in the loop for the replies. `ws.ErrNotConnected`, `ws.ErrNoReply` and `ws.ErrUnavailable` in the `api.Errors` of the route that sends (see `device/handler.go`) |
| A route only for accounts with a verified email | Register it on `g.verified` instead of `g.protected`, with `account.ErrEmailNotVerified` in its `api.Errors` |
| A route left out of the document | `api.Hidden()` |
| A write a client can retry without repeating it | `api.Idempotent()` on the route; the protected group already runs `middleware.Idempotency` |

A client that sends an `Idempotency-Key` header with a POST, PUT, PATCH or DELETE on a protected route gets the first answer again when it repeats the key, and the handler does not run twice. Nothing changes in the handler. Only a success is stored: a request the handler refused runs again. The stored answer is written after the handler returns, so a process that dies in between leaves the key free after two minutes; a write that must never repeat also takes the key as a `header:"Idempotency-Key"` field and puts it under a unique constraint in its own transaction.

### Add a route that acts in an organization

Data that belongs to an organization is reached under the organization's path, by its members only (ADR 0020).

1. The table references its tenant, in a column with this name: `organization_id bigint NOT NULL REFERENCES organizations (id) ON DELETE CASCADE`, with the feature listing `internal/org/migrations` in its `schema` in `sqlc.yaml`. The column is what makes it a table with tenant data.
2. Every query that reads, updates or deletes it compares the column with a parameter, `organization_id = $n`, also the ones that already find the row by its ID: `WHERE id = $1 AND organization_id = $2`. Without it, `GET /organizations/1/things/123` answers with a thing of organization 2. CI fails on a query that leaves it out (`TestQueriesOnTenantDataFilterByOrganization`). A query that crosses organizations on purpose, such as everything of one user or a purge, says why in a comment under its name: `-- cross-tenant: the purge of what expired`.
3. The route goes on `g.tenant`, with the organization in its path: `api.Get(g.tenant, "/organizations/{"+org.PathParam+"}/projects", h.List, api.Errors(org.ErrNotFound))`. The group answers 404 `org.not_found` to anyone who is not a member.
4. The input declares the parameter, so the document has it, by embedding `org.OrganizationInput`. The handler does not read it: it takes the organization from `orgID, userID, err := org.Entered(ctx)`, which is what `org.Handler.Enter` checked against the caller's memberships. On a route outside `g.tenant` that call fails with a 500, where a handler that reads the organization from its input would serve any organization to anyone signed in.
5. What only some roles may do takes a permission, named `<things>:<verb>`: add it to the roles that have it in `permissions` in `org/org.go`, and `api.Permissions(auth.RequirePermission, permission)` with `auth.ErrPermissionDenied` in the route's `api.Errors`. Inside a handler or a service, for a part of an action only some roles may do, ask `auth.Can(ctx, permission)`. A scope (`api.Scopes`) is for what a credential was issued for. A route that asks only for a permission is open to every credential of the member, so one that a limited credential must not reach asks for both.
6. A rule about one resource (only its author edits it) stays in the service, with its declared error.
7. A test through the router that names a resource of another organization under the path of the caller's own, with its real ID, and gets the 404 of a resource that does not exist (see `bootstrap/tenancy_test.go`).

The repository takes the organization as an argument of every method that reads or changes a row, next to the row's ID, and answers the feature's `ErrNotFound` for a row of another organization: the same answer as for a row that does not exist.

The check is for the filter that was forgotten. It reads each statement and not its meaning, and one comparison anywhere in the statement satisfies it: it does not see a filter on only one of two joined tables with tenant data, behind an `OR` or in a subquery. Write the comparison as `organization_id = <parameter>`, in that order. An upsert passes when the columns of its `ON CONFLICT` include `organization_id`. The same test file refuses a read of tenant data from SQL in a Go string, and a handler that reads `in.OrganizationID`. Row Level Security (roadmap 9.5) is the line behind it.

A job has no request, so `org.Entered` fails in its handler. It takes the organization from its payload, written by the request that enqueued it, and passes it to the same queries.

### Change the API contract

The contract is the OpenAPI document, built from the routes. CI's `api contract` job builds it for the branch and for the commit the branch left `main` at, and fails on a change that can break a client: a route, a parameter, a request field or a response field removed (a rename is a removal), a field or a parameter added as required or made required, a type, a format or a status changed.

1. Make the change additive when it can be: a new optional field, a new route, a new error on a route that could already fail. Additive changes pass.
2. To remove or rename something, add the new form first and move the clients to it. The PR that then removes the old form still fails the job, and is accepted like any other breaking change.
3. A breaking change that is wanted is accepted on its PR: the label `breaking-api`, and a `## Migration` section in the description that says what a client changes. The job reads both when it runs: run it again after adding them. A branch with a breaking change and no open PR fails.

The job compares with `main`, so a PR stacked on another branch also answers for that branch's changes. A route is in the comparison only if it is registered whatever the configuration says: never register one inside an `if` on a dependency.

`make openapi` in `app/` writes the document to `openapi.json` to look at or to diff by hand. It is not committed.

### Add a business rule and its error

1. The rule goes in one place: a function or method on the domain type in `<feature>.go` when it needs no storage, a method on the `Service` when it does. Never in a handler or a repository, except the storage invariants a repository enforces (`NormalizeEmail`).
2. Its error in the feature's `errors.go`, declared once:
   `var ErrOrderShipped = apperr.FailedPrecondition("order.already_shipped", "the order has already shipped")`.
   - The code is `<feature>.<rule>`, lowercase with underscores. It is part of the API contract: never rename one that shipped.
   - The message is safe to show to anyone. Never build it from an error or from user input; put specifics in `WithFields` or `WithMeta`.
   - Pick the kind by what the caller can do, using the table in [ADR 0003](docs/adr/0003-application-errors-and-business-rules.md). Ask "can the same request succeed later?" and "is the input itself wrong?".
3. Return it as is, or with the cause for the log: `return ErrOrderShipped.WithCause(err)`. Callers match it with `errors.Is`.
4. A test that asserts the rule returns exactly that error.
5. Regenerate the catalog of codes, `app/api/errors.md`: `go test ./cmd/api/bootstrap -run TestErrorCatalog -update` from `app/`. CI fails when it is out of date or a code is declared twice.

### Add a table or a query

Everything goes inside the feature that owns the table, `app/internal/<feature>/`.

1. A migration in `migrations/`, named by timestamp so it sorts after every other feature's: `20261128153000_create_orders.sql`, starting with `-- +goose Up`. Write it in the forms of "Change a table the app is using": CI lints every new migration. Never edit a migration that has been applied. If CI's `migration order` job fails, another migration merged first with a later version: rename yours with a current timestamp. `migrate` refuses a migration older than one already applied.
2. The queries in `queries/x.sql`, each with `-- name: Name :one|:many|:exec`. They may read a table of another feature; they write only this feature's. All SQL goes here: a write passed as a string to `Exec` in Go code fails CI.
3. For the feature's first table:
   - `migrations.go` with `//go:embed migrations/*.sql` and `var Migrations embed.FS` (copy `user/migrations.go`);
   - the feature added to `migrations.FS` in `internal/database/migrations`;
   - a block in `sqlc.yaml` whose `schema` lists this feature's migrations and those of any feature whose tables it reads or references.
4. `make sqlc`. The code lands in the feature's `internal/db`.
5. A `Repository` in `repository.go` that takes the pool, runs each query on `db.New(postgres.ConnFrom(ctx, r.pool))`, maps the generated rows to the feature's types and turns driver errors into the feature's errors in `classify` (`postgres.IsNoRows` -> `ErrNotFound`, `postgres.IsUniqueViolation` -> the rule the constraint enforces). Never return generated types past the repository.
6. Construct it in `container.go` and pass it to the services that use it.
7. A test next to the repository using `pgtest.New(t, migrations.FS)`: the whole schema, cloned from a template (see `user/repository_test.go`).
8. `make migrate` against your database.

### Change a table the app is using

A deploy applies the migration while the old code is still serving, and the new code starts after it. So a migration has to work with the code before it and the code after it, and must not hold a lock that requests wait behind. CI's `migration lint` job runs [squawk](https://squawkhq.com) on every migration a PR adds and fails on what it finds; the forms below pass it. A migration already on `main` is not edited, renamed or removed, and the job fails on that too.

Every migration starts with `SET lock_timeout = '5s';`. A statement that changes a table waits for its lock behind any transaction that is open on it, and every other query on the table then waits behind the statement. With the timeout the migration fails instead, and `migrate` is run again.

| Change | How |
|---|---|
| Create a table | `bigint GENERATED ALWAYS AS IDENTITY` for the key, `text`, `timestamptz`: squawk refuses `serial`, `int` and `smallint` keys, `varchar(n)` and `timestamp`. Its indexes go in the same migration, without `CONCURRENTLY`: nothing reads the table yet |
| Add a column | Nullable, or `NOT NULL` with a constant default. Never a default that is computed per row (`gen_random_uuid()`, `clock_timestamp()`): it rewrites the table |
| Fill a column | From a job, in batches of a few thousand rows that each enqueue the next (see Add a background job). Never an `UPDATE` in the migration: it is one transaction over the whole table, and squawk does not see it |
| Make a column `NOT NULL` | One migration adds `CONSTRAINT x CHECK (col IS NOT NULL) NOT VALID`. A later one runs `VALIDATE CONSTRAINT x`, then `ALTER COLUMN col SET NOT NULL`, which the valid check lets Postgres do without reading the table, then drops the check, with `-- squawk-ignore ban-drop-constraint` on the line above |
| Add a foreign key or a check | `NOT VALID` in one migration, `VALIDATE CONSTRAINT` in a later one. In the same migration the lock of the first would be held for the scan of the second |
| Add an index | `CREATE INDEX CONCURRENTLY`, in a migration of its own that goose runs outside a transaction (below) |
| Add a unique constraint | A unique index built concurrently, then `ADD CONSTRAINT x UNIQUE USING INDEX the_index` in a later migration, an ordinary one |
| Rename a column, change a type | Expand and contract (below). `RENAME` and `ALTER COLUMN ... TYPE` break the code that is running |
| Rename a table | Keep the name. When it has to change, the new table is filled and switched to like a new column, in the steps of expand and contract |
| Drop a column, a table or a constraint, or a `NOT NULL` | Only in a release after the one whose code stopped needing it, with `-- squawk-ignore ban-drop-column` (or `ban-drop-table`, `ban-drop-constraint`, `ban-drop-not-null`) on the line above and a comment that says since when |

An index built concurrently:

```sql
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '1h';
DROP INDEX CONCURRENTLY IF EXISTS orders_shipped_at;
CREATE INDEX CONCURRENTLY IF NOT EXISTS orders_shipped_at ON orders (shipped_at);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS orders_shipped_at;
```

- The timeout is long here, and only here. A concurrent build waits for every transaction that was open when it started, and its own lock stops no read and no write, so waiting costs nothing. With `5s`, one long report would cancel every attempt.
- Outside a transaction nothing is rolled back: the file holds this one change, and every statement in it can run twice.
- A build that fails leaves an index marked invalid, which `IF NOT EXISTS` alone would take for the finished one, and the migration would then count as applied without its index. Hence the `DROP` first. Its price: if the index already exists and is valid (built by hand, or the connection was lost after the build), running the file drops it and the table is without it until the new build ends. For an index that may already be in use, leave the `DROP` out and check `pg_index.indisvalid` by hand.

**Expand and contract** replaces a column in steps that are each safe to deploy and to roll back:

1. Expand. A migration adds the new column, nullable. The code writes both and reads the old one.
2. Backfill. Once step 1 is on every replica, a job copies the old column into the new one wherever they differ (`new IS DISTINCT FROM old`, which also repairs a row an old replica wrote during the rollout). It is done when a count of the rows that differ is zero: check it, since a batch that ran out of attempts stops the chain.
3. Switch. The code reads the new column and still writes both. Constraints on the new column (`NOT NULL`, an index) go in here, in the forms above.
4. Stop writing. If the old column is `NOT NULL` without a default, a migration first drops that. Then the code stops writing the old column.
5. Contract. The release after that one drops the old column.

A step is a release: the next one starts when the previous is on every replica and will not be rolled back. Run `make sqlc` in the PR that drops the column: a query that still names it stops compiling there, and CI does not run sqlc.

### Write to several repositories atomically

Wrap the writes in `store.WithTx` and use the `ctx` it hands you, never the outer one:

```go
err := s.store.WithTx(ctx, func(ctx context.Context) error {
    order, err := s.orders.Create(ctx, in)        // this feature's repository
    if err != nil {
        return err
    }
    if err := s.stock.Reserve(ctx, order); err != nil { // another feature's API
        return err
    }
    return s.store.Publish(ctx, EventPlaced, Placed{OrderID: order.ID})
})
```

The transaction travels in that `ctx`: every repository called with it joins the transaction, whichever feature it belongs to, and so do `Enqueue` and `Publish`. Returning an error, or panicking, rolls everything back. A `WithTx` inside another is a savepoint, so a method that needs atomicity asks for it without knowing whether its caller already did.

A call made with any other context, the outer `ctx` or `context.Background()`, runs outside the transaction and is not rolled back with it.

What must happen only if the write stays, and can be lost (dropping a cache entry, telling other replicas), goes in `postgres.AfterCommit(ctx, fn)`. `fn` runs once the outermost transaction has committed and never after a rollback; with no transaction in `ctx` it runs at once, so the method that writes registers it without knowing who called. Its failure is logged and changes nothing, and its context is not canceled with the request. What must not be lost is `Enqueue` or `Publish`, inside the transaction.

### Add a background job

Work caused by a request (send the receipt, process the upload) or by the clock (every hour) is a job on the queue. It survives a crash, is retried, and runs on one worker however many replicas there are (ADR 0004).

1. In the feature, a file `jobs.go`: the payload as a struct, the kind as a value that says what holds for every job of it, and the handler `func(ctx context.Context, payload T) error`:
   ```go
   // An export bills the customer: a run that failed is not tried again.
   var KindExport = queue.Kind[ExportJob]{Name: "report.export", MaxAttempts: 1, Timeout: 10 * time.Minute}
   ```
   The name is `<feature>.<job>`. A field left out keeps the queue's default: 3 attempts, the `default` queue (`Queue: "mail"` needs a worker that serves `mail`), no timeout. The handler has to be safe to run again: a job can run more than once. `MaxAttempts: 1` means a failed run is not tried again; a run cut short by a worker shutting down still starts over.
2. Enqueue it where the cause is written, inside the same transaction:
   ```go
   err := s.store.WithTx(ctx, func(ctx context.Context) error {
       // ...the write...
       return s.store.Enqueue(ctx, KindExport, ExportJob{ReportID: id})
   })
   ```
   The job gets the kind's queue and attempts, and a payload of another type does not compile. Options are for the enqueue that differs: `queue.After(time.Hour)`, `queue.Unique(key)` to enqueue an event once, `queue.In` and `queue.MaxAttempts` to override the kind.

   Jobs that share something with a quota of its own, a provider that takes four calls at a time or a tenant that must not take every worker, share a concurrency key: `Concurrency: queue.Concurrency{Key: "provider:acme", Limit: 4}` in every kind that calls it, or `queue.ConcurrencyKey("tenant:"+id, 2)` at the enqueue when the key comes from the payload. At most that many run at once, on however many workers; the others wait in the queue without holding one. A subscriber gets it with `events.WithEnqueue`. One value per key, declared once: see `mails.Concurrency`.
3. Register the handler in `registerJobs` in `bootstrap/worker.go`: `report.KindExport.Register(worker, ...)`, or `KindExport.Handle(worker, ...)` for a handler `func(ctx, job *queue.Job, payload T) error` that needs the job (see below). For the clock, also `kind.Schedule(worker, "35 6 * * *", payload)` (cron, UTC; `@daily` and its like, and `mon-fri`, are read too) or `kind.Periodic(worker, time.Hour, payload)`: either runs once per cluster. A time of day somewhere takes `queue.TimeZone(loc)`: the schedule then follows that place through daylight saving: the times the clocks skip run once after the gap, and a time they repeat runs the first time. Give a schedule with few slots a day `queue.CatchUp(2*time.Hour)`, or a deploy that lands on its minute costs the run.
4. A test that runs the write and finds the job with `queuetest.Enqueued[T](t, pool, kind.Name)`, after `queue.Install(ctx, pool)` on the test database (see `store/store_test.go`). To run it, register the handler on a worker that is never started and call `queuetest.RunNext(t, worker, kind.Name)`: it returns the handler's error, with nothing to wait for.

A worker hears of a job enqueued for now and starts it within milliseconds; a retry, a delayed job and anything it did not hear of wait for its poll (2 s). Nothing is configured for it. Two cases need a line: a pool that goes through PgBouncer in transaction mode cannot listen, so the worker takes `queue.WithNotifyConnect` with a direct connection (`NewWorker` in `bootstrap/worker.go`), or the client takes `queue.WithoutNotify()` and the worker polls; a service whose transactions that enqueue come near the rate of one commit at a time takes `queue.WithoutNotify()` too (`store.NewJobs`), since a commit that notifies holds a lock of the whole server (ADR 0017).

A worker started on a table that `queue.Install` has not brought up to its version exits with `queue.ErrSchemaOutdated`: `migrate` runs before the workers. `Install` itself gives up after five seconds behind a transaction that holds the table, and is run again.

A handler returns an error to be retried later, and `queue.Permanent(err)` when no retry can help. A panic is retried like an error, unless the handler is registered with `queue.PanicIsPermanent()`. A job out of attempts stays in `medusa_jobs` with `status = 'failed'` and its `last_error`; `queue.Client.Failed` lists them and `Retry(id)` puts one back. With `QUEUE_ADMIN_TOKEN` set, the worker serves both to an operator at `/queue/` on `WORKER_PORT`, with the depth of each queue and kind and a cancel by job (`queueadmin`): the token retries and cancels anything, so it is a secret of the deployment and the port stays off the public network.

A handler whose work has stages that are expensive to repeat (a download, a render, an upload) runs each as a step:

```go
upload, err := queue.StepValue(ctx, "upload", func(ctx context.Context) (Upload, error) { ... })
if err != nil {
    return err
}
return queue.Step(ctx, "publish", func(ctx context.Context) error { return publish(ctx, upload.Key) })
```

A step that returned nil is recorded on the job, under its lease, and a later run of the job skips it; `StepValue` also gives the later run what the step returned, stored as JSON (the key of a file, never the file). `Step` works only with the handler's `ctx`. See `account.PurgeSessions`.

- A step can still run twice, when the worker dies between its end and its record: it stays safe to repeat.
- Its name is stable. A rename runs the step again for the jobs already in the queue, and so does a value that changed shape.
- A handler has tens of steps, not thousands: they are read with the job at every claim.
- A step that is one short write to the database can be recorded with it: `Step` inside `store.WithTx`, with its `ctx`. One step per transaction, before any other write of it, and nothing slow in it, since it holds the job's row and the lease is renewed behind it.
- Steps say what one job did. A handler registered with `queue.Coalesce()` stands in for other jobs, so it does not run in steps.
- `jobs.Retry(id)` keeps the steps of a failed job; `jobs.RetryFromStart(id)` forgets them, for a step whose result turned out wrong. The queue admin shows the steps a job finished and offers both.

When the application keeps its own row for a job's work (a render, an export), three things keep the two in step:

- **The job is given up:** `queue.WithOnGiveUp(func(ctx, job, cause) error)` on every worker of the queue. It runs in the transaction that fails the job, also when the worker died and another one reaps it: end the row there, through `postgres.ConnFrom(ctx, pool)`. No network calls inside it.
- **The run lost the job:** the handler's `ctx` is canceled with the cause `queue.ErrLeaseLost` when another worker has the job or the database has been unreachable for most of the lease. Return then. Before a write only the current run may make, call `jobs.HoldsLease(ctx, job)` inside the write's transaction; for a side effect outside the database, store `job.LeaseToken` with it.
- **The work is no longer wanted:** `jobs.Cancel(ctx, key)`, by the key the job was enqueued with. A job that has not started is removed. One that is running has its handler's `ctx` canceled with the cause `queue.ErrCanceled` within a third of the lease, and is removed when the handler returns: no retry, no give-up hook. A handler that returns nil before it hears has succeeded, so one whose result must not be published after a cancel checks `HoldsLease` before publishing it. In a transaction, touch the job first (`Cancel`, `HoldsLease`) and the feature's own rows second, on both sides.

The worker serves `/metrics`, `/health` and the profiler (`/debug/pprof/`) on `WORKER_PORT`: `jobs_ready`, `jobs_oldest_ready_seconds`, `jobs_failed`, `jobs_wait_seconds`, `jobs_run_duration_seconds` and `jobs_runs_total`, by queue and kind. The dashboards and alert rules in `ops/` read these names: a metric that is added, renamed or removed changes them in the same PR, and `metrics/ops_test.go` fails until it does.

`job.Every` is only for work that belongs to one process, such as refreshing a cache it holds: every replica runs it, and nothing survives a crash. Never start a goroutine with `go` for long-lived work: nobody stops it, and a panic in it kills the process.

### Publish an event, or react to one

A fact that several features react to (an account was created, a post was published) is an event, not a chain of calls: the feature that produces it does not know who listens, and one reaction failing does not stop or repeat the others (ADR 0006).

1. The producer declares it in its `jobs.go`: the name as a constant (`const EventRegistered = "account.registered"`, `<feature>.<fact>` in the past tense) and its data as a struct.
2. It publishes where the fact is written, in the same transaction: `s.store.Publish(ctx, EventRegistered, Registered{UserID: id})` inside `store.WithTx`, with its `ctx`.
3. A reaction is a function `func(ctx context.Context, event events.Event[Registered]) error` in the feature that reacts, with a name of its own (`const SubscriberWelcome = "account.welcome"`).
4. Subscribe it in `registerJobs` in `bootstrap/worker.go`: `events.Subscribe(subscribers, account.EventRegistered, account.SubscriberWelcome, ...)`.
5. A test that runs the write and reads the event with `eventstest.Published[T](t, pool, name)`. To follow it to a reaction: `eventstest.Dispatch(t, worker)`, then `queuetest.RunNext(t, worker, subscriber)` (see `bootstrap/worker_test.go`, which does it on the worker's real wiring).

A reaction runs at least once: make it safe to repeat, with `event.ID` to recognize a repeat. Release a new subscriber before the release that starts publishing its event, or deploy the workers first: a worker that does not know a subscriber does not deliver to it.

Work with one known consumer stays a job (`store.Enqueue`). What the user must see in the same response stays a function call.

### Release a change behind a flag

A flag turns a new code path on for some callers before all of them, and off again without a deploy.

1. The name as a constant in the feature (`const FlagNewCheckout = "checkout.new_flow"`).
2. Branch where the two paths split, on the key the rollout is by, usually the tenant or the user:
   `if s.features.Enabled(ctx, FlagNewCheckout, tenantID) { ... }`. The same key always gets the same answer.
3. Roll it out by changing the row, from a script or SQL: `store.Set(ctx, FlagNewCheckout, flagstore.Flag{Percentage: 10})`, or `Allow: []string{"acme"}` for named callers. Processes pick it up at their next refresh (30 s by default).
4. When it is on for everyone, delete the flag, the `if` and the old path. A flag is temporary.

A flag that is not defined is off, and so is every flag when the store has never been reachable: write the code so that off is the safe path.

### Receive a webhook, or a callback from another service

1. Verify before anything else, on the raw body: `body, id, err := verifier.Verify(ctx.Request)` with a `webhook.Verifier` (Standard Webhooks: Svix, Resend, and Medusa's own `webhook.Signer`), or `webhook.HMAC{Header: ..., Prefix: ..., Secret: ...}.Verify` for a provider that signs the body into one header. Return the error as is: it answers 401 `webhook.invalid_signature`.
2. Store it before answering, once: enqueue a job with the raw body and `queue.Unique("<provider>:" + id)`. A redelivery finds the key taken and adds nothing, for as long as the finished job is kept (`queue.WithRetention`, 7 days by default); a provider that redelivers later than that runs again.
3. Answer 2xx. The work happens in the job's handler, which is retried from the stored body if it fails.

The route is public and outside `auth.Middleware`: the signature is the credential. Never process a webhook inline in its handler: the provider times out and redelivers, and a failure loses the event.

To send one: `signer.NewRequest(ctx, url, id, body)` and an `httpclient.Client` built with `WithSSRFGuard()` and `WithNoRedirects()` (the URL is the receiver's choice), from a job, with the same `id` on every retry. A URL the guard refuses (`httpclient.ErrAddressNotAllowed`) is returned wrapped in `queue.Permanent`.

### Cache a value, or tell every replica something

Both need Redis (`c.RedisClient`, nil when `REDIS_URL` is empty), so the feature works without it: the cache is skipped and the message has no other replica to reach.

- **Cache:** one `redis.NewCache[T](client, logger, "<feature>.<what>", ttl)` per kind of value, built in `container.go`. Read with `cache.Remember(ctx, key, load)` in the service. Where the source changes, drop the entry once the write is committed: `postgres.AfterCommit(ctx, func(ctx context.Context) error { return cache.Delete(ctx, key) })`, next to the write (see `forgetUser` in `account/service.go`). A `Delete` made inside the transaction lets a reader cache the old value again before the commit, and a `Remember` inside one caches a value that may roll back: read through the cache outside transactions. Nothing lives only in a cache.
- **Tell every replica:** `redis.Publish(ctx, client, channel, message)`, and a `redis.Subscribe(client, logger, channel, handle)` given to `lifecycle.WithServer` in `app.go`. A replica that is not connected at that moment never gets the message: use it for what can be lost, such as dropping an entry of a cache the process holds. A fact that must not be lost is an event (`store.Publish`).

### Send an email

Mail is sent from a job or a subscriber, never from a request: an SMTP server takes seconds to answer, and a failed send is retried by the queue.

1. Take a `mail.Sender` where the mail is sent (`c.Mail` in the container: SMTP when `MAIL_URL` is set, the log otherwise).
2. The message is a template in `app/internal/mails`:
   - `templates/receipt.txt`, with the subject and the text: `{{define "subject"}}Your receipt{{end}}` on the first line, the body below it. Every message has one.
   - `templates/receipt.html`, with what goes inside the layout. Optional: a message without it is text only.
   - In `mails.go`, the data the template reads and its declaration, added to `declared`:
     `var Receipt = mail.Template[ReceiptData]{Name: "receipt", Sample: ReceiptData{Total: "12.00 USD"}}`. Fill every field of the sample: it is what the template is checked with and what the preview shows.
3. In the handler of the job, render it and send it: `msg, err := mails.Receipt.Render(templates, mails.ReceiptData{...})`, then `msg.To = []string{u.Email}` and `sender.Send(ctx, msg)`. The kind of the job takes `Concurrency: mails.Concurrency`, so every job that sends mail shares the limit of the mail server. `From` defaults to `MAIL_FROM`. A render that fails is returned in `queue.Permanent`: the same data fails the same way.
4. Return the error of the send, wrapped with `queue.Permanent` when `mail.IsPermanent(err)` says no retry can help (see `account.Welcome`).
5. Test the handler with a `mailtest.Sender`: assert on `outbox.Sent().To(address).Subject(subject)`, and use `outbox.FailWith(err)` for a server that is down (see `account/jobs_test.go`).

`mails.Load` parses every template and renders each with its sample, when the app starts and in `mails_test.go`. So a template that does not parse, has no declaration, or reads a field its data does not have in a branch the sample reaches fails the test, not the first message. A link in an `.html` template is http, https or mailto: any other scheme is refused when the template is rendered. `make run` serves every message with its sample at `/dev/mail`, in development only.

In an `.html` template data is escaped for where it lands. The subject and the text are plain text and are not escaped. `layout.html` and `layout.txt` wrap every message, and a file that starts with `_` is a piece any template can use (`_button.html` is `{{template "button" .}}`). Styles go inline: mail clients drop `<style>` and scripts.

A job can run twice, so a message can be sent twice. Load what the message says inside the handler, from the ID in the payload, so a retry sends current data.

### Report errors to a tracker

Medusa ships no tracker; it gives one function to call per source, each with the error, the request ID and the caller in its context.

- **Requests:** `middleware.ReportErrors(func(c *medusa.Context, err error) { ... })`, before `middleware.Recover`. It is called for every error behind a 5xx response, panics included (`*middleware.PanicError` has the stack), and never for a 4xx.
- **Jobs:** `queue.WithOnFinish(func(ctx, job, took, err) { ... })`, the same hook that feeds the metrics. A panic is a `*queue.PanicError`. Report when `job.Attempt == job.MaxAttempts` to hear of a job once, when it is given up.

Inside either, `medusa.RequestIDFrom(ctx)` and `auth.PrincipalFrom(ctx)` say which request and whose, and with the `tracing` battery set up, the log line of the error carries its `trace_id`. One ID follows the work: the request's ID is stored with the jobs it enqueues, set again in their handlers, and sent as `X-Request-ID` by `httpclient` and by `webhook.Signer.NewRequest`, where the next service's `RequestID` middleware adopts it.

### Change the auth storage

The features `session`, `token` and `identity` of the app are also what `medusa gen auth` writes into other applications: `cmd/medusa/internal/authgen/templates` holds a copy of each of their files, apart from tests and generated code, and a test fails when a copy differs.

1. Change the feature in `app/internal/<feature>` as any other, with its tests.
2. Copy it to the templates: `go test ./internal/authgen -run TestTheTemplatesAreTheExampleAppsFiles -update` from `cmd/medusa/`. CI fails until this is done.
3. An entry in `cmd/medusa/CHANGELOG.md`: applications that generated the files before do not get the change, so say what to change by hand, and write a new migration in the forms of "Change a table the app is using" for a table that changed.

Keep these features free of the app's other packages: a file that imports `app/internal/user` would not compile in the application it is written into.

### Add something to Medusa

A new **battery** is a new module: its own directory with a `go.mod`, added to `go.work` and, if the app uses it, to the app's `require` and `replace` and the `COPY` lines in `app/Dockerfile`. It is for an integration with a heavy or opinionated dependency that many APIs need. Its API may use that dependency's types.

Code for the **core**, only if every answer is yes:

- Would a different API, with different users and data, use it unchanged?
- Does it avoid app concepts (users, IDs, config, a specific database)?
- Does its signature use standard library types (`context.Context`, `http.Handler`, `*slog.Logger`) or Gin at the edge?

Then: add it with a test next to it, keep the exported surface small, and run the Medusa checks. Medusa is versioned with semver; every exported name is a promise.

### Release a module

Every module (the core and each battery) is versioned and released on its own, with semver. While a module is `v0`, a breaking change bumps the minor version.

1. Each change lands with its entry under `[Unreleased]` in that module's `CHANGELOG.md` (`CHANGELOG.md` at the root for the core, `<battery>/CHANGELOG.md` for a battery). It is written for users, and a breaking change leads its line and says how to migrate.
2. To release, a PR renames `[Unreleased]` to the version with the date and adds a new empty `[Unreleased]` above it, then merges.
3. Check that `main`'s head is that merge commit (a tag on the wrong commit is permanent: the Go proxy caches it, and the only fix is a `retract` and a new version). Then tag it with an annotated tag: `v0.2.0` for the core, `<battery>/v0.2.0` for a battery. Push the tags one at a time: GitHub starts no workflow for a push of more than three tags. `release.yml` creates the GitHub release from the changelog section and publishes the version to the Go proxy.
4. The core goes first. A battery that requires the core (`auth`) then gets a PR raising its `require` to the new core version, and is tagged after that PR merges.
5. The command, `cmd/medusa` (tag `cmd/medusa/v0.2.0`), goes last: it is tagged after the batteries its templates import, and the versions it tells an application to `go get` (`nextSteps` in `cmd/medusa/internal/authgen`) are ones that exist.

`main` only takes merges from PRs whose `ci` check passed.

## Commands

| Where | Command | Does |
|---|---|---|
| root | `go test ./... ./api/... ./auth/... ./auth/oidc/... ./cmd/medusa/... ./env/... ./mail/... ./postgres/... ./redis/... ./storage/... ./tracing/... ./ws/... ./app/...` | Tests every module (`./...` alone is only the core) |
| root | `go vet ./... ./api/... ./auth/... ./auth/oidc/... ./cmd/medusa/... ./env/... ./mail/... ./postgres/... ./redis/... ./storage/... ./tracing/... ./ws/... ./app/...` | Vets every module |
| `app/` | `TEST_DATABASE_URL=postgres://... go test ./...` | Also runs the database tests (skipped without the URL) |
| `app/` | `TEST_REDIS_URL=redis://... go test ./...` | Also runs the tests that need Redis (skipped without the URL) |
| `app/` | `make up` / `make down` | Starts / stops what the app runs against locally: Postgres, Redis, Mailpit and Jaeger (`compose.yaml`, matching `.env.example`) |
| `app/` | `make run` / `make dev` | Runs the API / with hot reload |
| `app/` | `make worker` | Runs the worker that executes queued jobs |
| `app/` | `make migrate` | Applies pending migrations and installs the tables of the job queue, the idempotency store, the websocket backplane and the one-time store |
| `app/` | `make openapi` | Writes the OpenAPI document to `openapi.json`, with no server or database (`go run ./cmd/openapi`) |
| `app/` | `make sqlc` | Regenerates every feature's `internal/db` (Docker; the `sqlc` 1.30.0 release binary run in `app/` gives the same output) |
| root | `docker build -f app/Dockerfile .` | Builds the API image |

## Rules

- The core never imports a battery, the app, GORM, a database driver, a config loader or a logger other than `log/slog`.
- A battery imports at most the core and its own integration, never the app or another battery.
- Never run `go work sync`: it raises every module's dependencies to the highest version any of them uses.
- Generated code (each feature's `internal/db`, `app/api/errors.md`, the templates of `cmd/medusa`) is regenerated, never edited. The OpenAPI document is not generated into the repo: it is built from the routes when the API starts, and served at `/openapi.json` and `/docs` when `DOCS_ENABLED` is on. CI compares it with the base's and fails on a breaking change the PR does not accept (see Change the API contract).
- Migrations never run on API startup, and a migration on `main` is never edited. A new one passes CI's `migration lint`, and what renames or removes goes through expand and contract (see "Change a table the app is using").
- Every error a client can see is an `apperr` error declared in an `errors.go`, with a `domain.rule` code. Causes go in `WithCause` and reach the log, never the response.
- A link that verifies or changes an address is followed by its account, signed in (`g.protected`): the token proves the mailbox, the session proves the password. Only the reset link works alone, since it is how an account without a session is taken back.
- A link that proves someone received a mail (a password reset, a verification) carries an `auth.OneTimeTokens` token in its fragment, is redeemed in the transaction of the write it allows, and its request endpoint answers the same for every address when anyone can call it: the lookup and the mail are a job's. A route that takes the caller's password (the change of address) may say an address is taken, as registration does.
- A route whose body carries a password goes on `g.sensitive`, which runs no `middleware.Idempotency`, and refuses an `Idempotency-Key` (`account.ErrIdempotencyKeyWithPassword`): the middleware keeps a fast hash of the body.
- A change that takes an account over (its password, its address) asks a signed-in caller for the current password again (`reauthenticate` in `account/service.go`), and answers a wrong one with a declared 400, never a 401. A link that confirms an address is bound to that address: the address is part of the token's purpose (`emailChanges`).
- A sign-in at an identity provider is tied to the browser that started it: the `oidc.Flow` is kept on the server under a cookie of that browser, and read once. It ends with a single-use code in the fragment that the frontend trades with a POST, never with tokens in a URL, and the code is the starting page's own: the sign-in starts with the hash of a verifier that page keeps, and the code is traded only with the verifier and for the intent it was started with. Only an account with a verified address links a provider, and a password reset removes the links. A provider account is matched to an account by provider and subject; by email only once, when the provider verified it and the account's address is verified too.
- A credential that lasts never travels in a URL: URLs end up in proxy logs, histories and `Referer` headers. A connection that cannot send a header (`EventSource`, `WebSocket`) is opened with a single-use ticket from `auth.Tickets`.
- A websocket is served by the `ws.Hub` built in `container.go`, under a key that names who is at the other end, and authenticated before `Serve`. Code that writes to one calls `Send` or `Request` with the key and never keeps the `Conn`: the socket may be on another replica. Its reading loop keeps reading until `Read` fails. A message is written at most once: what must not be lost is a job that sends it again. The hub is given to `lifecycle.WithServer`, and `Hub.Drain` runs in a stop hook, with a deadline. A socket opened with a ticket is closed after the lifetime of an access token, as the app's device socket is: nothing else ends it when its user signs out. `Hub.Disconnect` closes one sooner, best effort.
- A service that only verifies tokens never holds a key that signs them: it uses `auth.NewVerifier` on the issuer's `/.well-known/jwks.json`, with the issuer and, for an identity provider, `auth.WithAudience`. Never share `JWT_SECRET` or a private key with it.
- A table with tenant data has an `organization_id`, and every query that reads, updates or deletes it compares that column with a parameter, or says why not in a `-- cross-tenant:` comment under its name. CI fails on a query that has neither.
- A request acts in the organization its path names (`g.tenant`), and nothing on the server remembers one for the user. The membership is read at every request and never taken from the token. Handlers take the organization from `org.Entered(ctx)`, not from their input, and every query on tenant data filters by it.
- Who may call a route is decided at the route: `auth.Require(scope)` for what the credential allows, `auth.RequirePermission(permission)` for what the caller's role allows, `auth.Enrich` for what needs a lookup per request (the tenant, the role and its permissions). No code compares a role by name outside `org`. Whether the caller may touch one resource is a business rule in the service, with its declared error.
- Business code never imports `httperr` or chooses an HTTP status: it picks a `Kind`, and the edge maps it.
- Logging is `log/slog`, built once in `container.go` and passed down.
- Register global middleware before any route: Gin does not apply `Use` to routes that already exist.
- Repository methods take `ctx` first, and driver errors (`pgx.ErrNoRows`, `pgconn.PgError`) never leave the repositories: they become the feature's errors.
- A repository takes its connection from `postgres.ConnFrom(ctx, pool)` on every call, so it works inside and outside a transaction. Code that needs a transaction uses `store.WithTx` and passes its `ctx` on.
- Only a table's owner writes it. A feature never imports another feature's `internal/db`, which the compiler refuses, and never writes its tables in its own queries, which CI refuses.
- Never send `err.Error()` to a client. Declare an error for the case, or let it become `server.internal`.
- Features depend on each other in one direction (`account` imports `user`). When two features need each other, the shared part is a third feature, or one publishes an event the other subscribes to. Writes across features share a `store.WithTx`.
- Calls to other services go through `httpclient`, one client per service, never `http.DefaultClient`: it has no timeout. A client of one service that requests or jobs wait on takes `httpclient.WithBreaker`, with `OnStateChange` logged, so a provider that is down costs each call nothing instead of its timeout and retries; not a client that calls many hosts, where one host would stop the calls to all. A job that calls through a breaker gets attempts that outlast its cooldown (30 s by default: more `MaxAttempts`, or a longer `queue.WithBackoff`), since each attempt made while it is open fails at once, and returns `httpclient.ErrBreakerOpen` as it is, never in `queue.Permanent`. A client that sends requests to URLs someone else chose (a presigned upload, a callback, a webhook endpoint) is built with `httpclient.WithSSRFGuard()`, and with `httpclient.WithNoRedirects()` unless it has to follow them (a file to fetch). The guard refuses any address that is not public, checked after the name is resolved; list an internal service or a local object store with `httpclient.AllowNetworks`, and the deployment's own public ranges with `httpclient.DenyNetworks`. Its `httpclient.ErrAddressNotAllowed` is handled where the request is made or becomes a 500; in a job, return it wrapped in `queue.Permanent`: no retry changes it. A dependency's rejection (`*httpclient.StatusError`) is handled where it is made or it becomes a 500; never forward a dependency's status or body to a client. In tests the client gets an `httpclienttest.New(t)` as its transport (`httpclient.WithTransport`), in place of the guard: no test calls a real service.
- Every goroutine has an owner that stops and waits for it: a `job`, a `lifecycle.Server`, or a function that waits before returning.
- A job is enqueued, and an event published, in the transaction of the write that causes it (`store.Enqueue` and `store.Publish` with the `ctx` of `store.WithTx`), never after the commit: a crash in between would lose it. Handlers and subscribers are safe to run twice.
- Split a package by feature before it reaches about 50 files.
