# Medusa app

An HTTP API built on [Medusa](../README.md): email and password accounts with JWT access and refresh tokens, a server-sent events stream per user, Postgres, and optional Redis and object storage. It runs as a real application and is the starting point for new ones.

## Stack

| Concern | Choice |
|---|---|
| HTTP | Gin, through Medusa's handler adapters and middleware |
| Database | Postgres via pgx v5 (`pgxpool`) |
| Queries | sqlc, generated from each feature's `queries/` into its own `internal/db` |
| Migrations | goose, versioned SQL in each feature's `migrations/`, merged into one history and embedded in the binary |
| Logging | `log/slog`, JSON on stderr |
| Events | `github.com/imlargo/sse` |
| Rate limiting | `github.com/imlargo/ratelimit` |
| API contract | Medusa's `api` battery on Huma: typed routes, OpenAPI 3.1 built at startup, served at `/docs` outside production |

## Running locally

You need Go and Docker.

```sh
cp .env.example .env    # works as it is with the services below
make up                 # Postgres, Redis, Mailpit and Jaeger (compose.yaml)
make migrate            # apply pending migrations, install the job queue
make run                # or `make dev` for hot reload with air
make worker             # in another terminal: runs the queued jobs
```

| Service | Where | For |
|---|---|---|
| Postgres 17 | `localhost:5432` | The database, and the test databases |
| Redis 8 | `localhost:6379` | Rate limits and the event stream shared between replicas |
| Mailpit | `localhost:1025`, read the mail at `http://localhost:8025` | Every message the app sends |
| Jaeger | `localhost:4318`, read the traces at `http://localhost:16686` | OpenTelemetry traces |

`make down` stops them and keeps the database's data; `docker compose down --volumes` deletes it. To run against your own servers instead, change their URLs in `.env`, and remove `MAIL_WITHOUT_TLS` with any `MAIL_URL` that is not Mailpit: it sends mail in the clear. An empty `REDIS_URL`, `MAIL_URL` or `OTEL_EXPORTER_OTLP_ENDPOINT` turns that part off.

The API listens on `http://localhost:8000`. `/health` and `/ready` are the probes, `/metrics` is the Prometheus endpoint (with `ADMIN_PORT` set it moves to that port, next to the probes and the profiler under `/debug/pprof/`), and the routes live under `/v1`. `cmd/api/bootstrap/routes.go` lists all of them.

Every variable is documented in `.env.example`. The config is validated once at startup, and every problem is reported together.

## Migrations

Migrations run as their own step, never on API startup, so replicas cannot race each other through the same one:

```sh
make migrate                                                              # locally
docker run --rm --env-file .env --entrypoint /usr/local/bin/migrate <image>   # from the image
```

Each feature keeps the migrations of the tables it owns in its own `migrations/`, and `internal/database/migrations` assembles them into one history. `user/migrations/00001_create_users.sql` reproduces the table GORM's `AutoMigrate` used to create, with `IF NOT EXISTS`: a database created by an earlier version adopts it unchanged, and goose records it as applied.

To change the schema, add a file named by timestamp to the feature's `migrations/`, then run `make sqlc` so the generated queries follow it. The steps are in [AGENTS.md](../AGENTS.md), "Add a table or a query".

## Tests

```sh
go test ./...   # unit tests; the tests that need a database or Redis are skipped

# also those, on the services of `make up`
TEST_DATABASE_URL='postgres://medusa:medusa@localhost:5432/medusa?sslmode=disable' TEST_REDIS_URL=redis://localhost:6379 go test ./...
```

Database tests use `pgtest.New(t, migrations.FS)` from the `postgres` battery. It creates a database per test on that server, cloned from a migrated template, and drops it at the end. The template stays, one per version of the migrations, until `docker compose down --volumes`. In CI, set `REQUIRE_DB_TESTS=1` so a missing database fails the run instead of skipping it.

## Code generation

Generated code is committed and never edited by hand.

| Command | Regenerates | From |
|---|---|---|
| `make sqlc` | each feature's `internal/db` | that feature's `migrations/` and `queries/` (`sqlc.yaml`) |

It runs a pinned image (`sqlc/sqlc:1.30.0`) and needs Docker. The OpenAPI document is not generated: it is built from the routes when the API starts.

## Building the image

The build context is the repository root, because the app compiles against the Medusa module one directory up:

```sh
docker build -f app/Dockerfile .
```

## Starting a new project from this app

Copy `app/` into a new repository and change the module path in `go.mod` and in the `github.com/imlargo/medusa/app/...` imports. Then drop the `replace github.com/imlargo/medusa => ../` line and require a released Medusa version.
