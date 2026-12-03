# Architecture

How the system fits together and how it behaves at runtime. Where code goes and how to add things is in [AGENTS.md](../AGENTS.md); why it is laid out this way is in [ADR 0001](adr/0001-separate-medusa-from-the-app.md).

## Modules, one direction

```mermaid
flowchart LR
    subgraph app["app/ (github.com/imlargo/medusa/app)"]
        cmd["cmd/api, cmd/migrate"]
        bootstrap["bootstrap: container, routes"]
        features["features: user, account, events"]
        infra["config, migrations, queries, sqlc"]
    end
    subgraph batteries["batteries (one module each)"]
        pg["postgres, postgres/pgtest (pgx, goose)"]
        auth["auth (golang-jwt, Gin)"]
        storage["storage (AWS SDK v2)"]
        envb["env (godotenv)"]
    end
    subgraph medusa["/ core (github.com/imlargo/medusa)"]
        edge["medusa, middleware, health handlers (Gin)"]
        core["apperr, httperr, httpserver, lifecycle, job, metrics (stdlib types)"]
    end
    app --> batteries
    app --> medusa
    auth --> edge
    edge --> core
```

- **The core** knows HTTP, errors, lifecycle, health and metrics. It knows nothing about users, databases or configuration.
- **The batteries** each wrap one integration: `postgres` the pool, migrations and test databases, `auth` JWT tokens and the middleware, `storage` S3-compatible object storage, `env` typed environment variables. An app pays for a battery's dependencies only if it imports it.
- **The app** owns everything specific to this product: its features, schema, queries, config and routes. It imports Medusa's public packages and nothing else from it.
- **Within Medusa**, only the edge (the root package, `middleware` and the health handlers) depends on Gin. The rest takes standard library types.

## Features inside the app

The app is split by feature. Each feature package holds its types, rules, errors, storage, service and handler; inside one, the layers are files:

```mermaid
flowchart TD
    routes["routes.go: middleware + routes"] --> handler
    subgraph feature["internal/account (a feature)"]
        handler["handler.go: request types, (result, error) methods"] --> service
        service["service.go: use cases and rules that need storage"]
        errs["errors.go: declared apperr errors"]
    end
    service --> userpkg
    subgraph userpkg["internal/user (a feature)"]
        model["user.go: User, NormalizeEmail"]
        repo["repository.go: sqlc rows to User, driver errors to user errors"]
    end
    repo --> sqlc["sqlc: generated queries"] --> pg[("Postgres via pgxpool")]
```

- Features depend on each other in one direction: `account` uses `user`, never the reverse.
- Generated `sqlc` types never leave a repository, and neither do driver errors.
- `internal/store` holds every feature's repository, for writes across features in one transaction.

## Startup

`cmd/api/main.go` calls `run`, which builds the app and runs it, and always closes it on the way out.

1. **`config.Load`** reads `.env` when present and the environment, then validates. Every problem is reported in one error, and the process exits without starting anything.
2. **`NewContainer`** opens the dependencies in order:
   - the slog JSON logger
   - the Postgres pool (pinged)
   - the store
   - the JWT signer
   - Redis (optional, pinged)
   - the SSE broker, on a Redis stream when Redis is configured
   - the websocket hub, with its backplane: Postgres with `SOCKET_BACKPLANE=postgres`, otherwise Redis when it is configured
   - object storage (optional, bucket checked)
   - Prometheus metrics
   - the rate limiter

   If any step fails, everything already opened is closed before the error is returned.
3. The health service registers one check per dependency (database, plus Redis when configured). Services and handlers are built on top of the container.
4. **`newRouter`** builds the Gin engine, and **`httpserver.New`** wraps it.
5. **`lifecycle.New(...).Run`** starts the server and blocks until SIGINT/SIGTERM, context cancellation or a server failure.

The API never migrates the database. Migrations are a separate step (see Deployment).

## Request lifecycle

Middleware runs in this order:

| Order | Middleware | Scope | Effect |
|---|---|---|---|
| 1 | access log | all | One slog line per request, level by status |
| 2 | `middleware.RequestID` | all | Reuses a client `X-Request-ID` only if it is a valid UUID, otherwise generates one; echoed in the response and the body, and carried in the request's context so every log line written with it has `request_id` (`medusa.LogHandler`) |
| 3 | `middleware.SecureHeaders` | all | `X-Content-Type-Options: nosniff` and `Content-Security-Policy: frame-ancestors 'none'` |
| 4 | `middleware.CORS` | all | Configured origins plus the server's own URL |
| 5 | `middleware.BodyLimit` | all | Bodies over `MAX_REQUEST_BODY_BYTES` fail with 413 |
| 6 | `middleware.Metrics` | all but event streams and websockets, when enabled | Count and duration per route template |
| 7 | `middleware.Recover` | all | A panic is logged with its stack and answered as a `server.internal` problem; the access log and metrics above it record a 500 |
| 8 | `middleware.Timeout` | all but event streams | The request's context gets a `REQUEST_TIMEOUT` deadline; work past it answers 503 `server.timeout` |
| 9 | `middleware.RateLimit` | `/v1` | 429 over quota; credential endpoints get a tighter rule |
| 10 | `auth.Middleware` | protected `/v1` routes | Valid bearer token (signature, expiry, issuer) required; puts the caller, a `Principal`, in the request's context, where handlers, services and the jobs they enqueue read it |
| 11 | `middleware.Idempotency` | protected `/v1` routes | A POST, PUT, PATCH or DELETE with an `Idempotency-Key` header runs once per user and key; the same key again answers with the stored response |

Routes outside `/v1` are deliberately free of auth and rate limiting:

- `/health` and `/ready` keep answering orchestrators while the app sheds load.
- `/metrics` is only registered when metrics are enabled. It should be restricted at the network layer, or moved: with `ADMIN_PORT` set the API opens a second listener (`admin.New`) with `/metrics`, `/health`, `/ready` and the profiler under `/debug/pprof/`, and `/metrics` is no longer on the public port. The probes stay on both. The admin listener asks for no credential and binds `HOST` like the API, so its port must not be published. Its requests skip the middleware of the API (rate limit, timeout, access log) and are not counted in `http_requests_total`. It waits a second for its requests at shutdown and then closes their connections, which ends a profile that is running; the process then reports that shutdown as timed out.
- `/ready` tolerates a blip: a dependency that fails its check is reported as `degraded` and the instance stays ready for `READINESS_GRACE` (15 s), then becomes unready, and is ready again at the first check that passes (`health.WithGrace`). Every replica checks the same database, so without the grace a failure of a second takes all of them out of the load balancer at once. Three limits: a check that has never passed gets no grace, so a replica that starts broken is never counted in; the grace comes on top of the prober's own failure threshold, so one of the two is enough; and it covers a check that fails, not one that hangs, since a hung check makes the probe itself slow and the prober times out. During the grace the routes that need the dependency answer 5xx.
- `/docs` and `/openapi.json` are served only when docs are enabled, which is off by default in production. The document is OpenAPI 3.1, built by the `api` battery from the routes as they are registered (ADR 0008): the types that bind and validate a request are the ones that document it.

Inside a route, a `medusa.Handle*` adapter:

1. binds and validates the JSON body (failures become a 400 or a 413);
2. calls the handler;
3. writes either the success envelope or the error.

## Errors

```mermaid
flowchart LR
    pg["pgx error"] -->|classify| domain["user.ErrNotFound / ErrEmailTaken (apperr)"]
    rule["business rule"] --> declared["feature error (apperr)"]
    domain --> adapter["medusa.Handle -> WriteError"]
    declared --> adapter
    adapter -->|"httperr.Status(kind)"| body["application/problem+json: type, title, status, detail, code, errors, request_id"]
    adapter --> log["cause -> gin errors -> access log"]
```

The standard (kinds, codes, statuses) is [ADR 0003](adr/0003-application-errors-and-business-rules.md).

- **Declared errors.** An `*apperr.Error` anywhere in the chain sets the status, through its kind, and the stable `code` (`user.email_taken`). Business code never picks an HTTP status.
- **Context errors.** A canceled request context means the client went away and answers 499. An expired deadline answers 503 with a retry message. Neither counts as a 500.
- **Unclassified errors** become a 500 with code `server.internal` and a generic message.
- **Causes** are added to Gin's error list. The access log prints them in its `error` field; the response body never contains them.
- **Login failures** answer the same 401 whether the email exists or not.

Response shapes (a nil slice in `data` is always sent as `[]`, never `null`):

```json
{"status": 200, "success": true, "message": "ok", "data": {}, "request_id": "..."}
{"type": "about:blank", "title": "Not Found", "status": 404, "detail": "user not found", "code": "user.not_found", "request_id": "..."}
{"type": "about:blank", "title": "Bad Request", "status": 400, "detail": "some fields are invalid", "code": "request.validation_failed",
 "errors": [{"field": "email", "message": "invalid email format"}], "request_id": "..."}
```

## Data

| Concern | How |
|---|---|
| Connection | `pgxpool`: 25 max connections, 1 h lifetime, 10 min idle; pinged at startup |
| Ownership | Each table belongs to the feature whose migrations create it, and only that feature writes it (ADR 0007). A test in CI fails on a query that writes another feature's table |
| Schema | goose migrations in each feature's `migrations/`, merged into one history (`migrations.FS`) and embedded in the `migrate` binary |
| Queries | Hand-written SQL in each feature's `queries/`, compiled by sqlc into that feature's `internal/db`, which no other feature can import |
| Query logging | Every statement in development; statements over 200 ms as warnings in any environment |
| Readiness | `/ready` pings the pool and Redis concurrently, bounded by 5 s |
| Transactions | `store.WithTx(ctx, fn)` gives `fn` a context that carries the transaction; every repository, job and event called with it joins, whichever feature it belongs to. Nested calls are savepoints. Work registered with `postgres.AfterCommit` runs once the outermost one has committed, and not at all after a rollback |
| Cache | With `REDIS_URL`, `GET /v1/auth/user` answers from a copy of the user kept for 5 minutes, without the password's hash. A write to the user drops the copy after its commit |
| Tests | `pgtest.New(t, migrations.FS)` creates a migrated database per test on `TEST_DATABASE_URL` and drops it afterwards. What a test would otherwise wait for or fake by hand has a helper: `queuetest` and `eventstest` read what was enqueued or published and run one job at a time in the test's goroutine, `mailtest.Sender` keeps the mail, `httpclienttest` answers outbound calls |

The baseline migration (`00001`) matches the table GORM created, so existing databases adopt it without changes. The schema is the single source for both goose and sqlc, so the queries are checked against it at generation time.

## Passwords

- **Stored as argon2id**, with the parameters OWASP recommends, in a string that carries its own parameters and salt.
- **The policy is length:** 12 to 128 characters, and no rules about which characters. A password it rejects answers `password.too_short` or `password.too_long`.
- **Older hashes move on their own.** A bcrypt hash, or an argon2id one with weaker parameters, still signs its owner in, and is replaced at that sign-in.
- **Sign-in takes the same time** for an unknown email as for a wrong password.

## Sessions

Signing in returns two tokens with different jobs.

| | Access token | Refresh token |
|---|---|---|
| What it is | A signed JWT | An opaque random value |
| Lives | `JWT_TOKEN_EXPIRATION` (15 minutes) | `JWT_REFRESH_EXPIRATION` (7 days) |
| Where it is checked | By its signature, with no lookup | In the `refresh_tokens` table, by its hash |
| Used for | Every request to a protected route | `POST /v1/auth/refresh` and `/v1/auth/logout` only |

- **The access token is signed** with the first key of `JWT_PRIVATE_KEYS` (Ed25519, EdDSA) and names it in its `kid` header, or with `JWT_SECRET` (HS256) when no key is configured. A token is verified with the key it names and with no other: `none`, another algorithm and an unknown key are refused (ADR 0011).
- **The public keys are served** at `/.well-known/jwks.json`. A service that needs to know who calls it verifies the tokens with `auth.NewVerifier` on that URL and never holds a key that signs.
- **A key is replaced in three deploys**, each changing only `JWT_PRIVATE_KEYS`: the new key added last, so every replica accepts it; moved first, so it signs; the old one removed once its last token has expired (`JWT_TOKEN_EXPIRATION`). Between the first two, wait the five minutes a cache may keep the old key set. Leaving `JWT_SECRET` is the same: set `JWT_PRIVATE_KEYS` next to it, then remove it. During the deploy that adds the first key a replica still on the old configuration refuses the tokens the new ones sign, and the client gets a new one with its refresh token.
- **Rotation.** Each refresh returns a new refresh token and retires the one used.
- **Reuse ends the session.** A retired token presented again was copied, so every token of that sign-in is deleted and both holders sign in again.
- **Bursts can be allowed.** With `JWT_REFRESH_REUSE_GRACE` (off by default), a token presented again within that window is the client's own burst: each request gets a token, and when one of them is rotated the others are retired. Without it, two refreshes racing with the same token count as a reuse. The window trades detection for convenience: a thief replaying inside it is not told apart.
- **Logout** deletes the session's tokens. The access token already issued works until it expires, which is why it is short-lived.
- **Cleanup.** The worker deletes expired refresh tokens, expired one-time tokens, stale counts of failed sign-ins and the device tokens that ran out daily (`account.purge_sessions`).
- **Sessions.** A sign-in and every token rotated from it are one session. Its ID is the `sid` claim of its access tokens, so a request says which session it comes from. `GET /v1/auth/sessions` lists the user's sessions with when each started, when it last got new tokens and the `User-Agent` of the client that last used it, and marks the caller's. `DELETE /v1/auth/sessions/{id}` ends one, `DELETE /v1/auth/sessions` every other one. An access token signed before sessions had IDs names none: it is listed with no session marked, and ending the others answers 422 `account.current_session_unknown` until it is refreshed.
- **Sign-ins are slowed per account.** The rate limiter counts per client address, which passwords tried on one account from thousands of addresses stay under. `throttle` counts the failed sign-ins of each email in `login_attempts`, under a hash of the normalized address, whether it has an account or not. The first 5 in a row are free; after that the account waits 1 second, doubling with each failure up to 15 minutes. A sign-in made during the wait answers 401 `account.invalid_credentials` like a wrong password and takes as long as one, tries no password and is not counted. A success starts over the count the sign-in was in, and a password reset or 24 hours without attempts the account's; a shorter quiet time would let someone fail 14 times, wait it out and guess faster than the longest wait allows. The count is in Postgres, so it is the same on every replica and needs no Redis. Known limits:
  - It bounds the guesses at one account, about 100 a day. It does nothing against one or two common passwords tried on every account, which stay inside the free attempts: that is the breached-password check's and the rate limiter's.
  - A sign-in from a client the account does not know still gives someone who guesses 5 free attempts again when it succeeds. One from a known client gives none back.
  - A device token is a count of its own: someone who steals one from a client gets about 100 guesses a day more, for as long as the token lasts. An account keeps 10.
  - The current password a signed-in caller is asked for again (a change of password or of address) is slowed the same way, in a count of its own per account: a stolen access token gets about 100 guesses a day there, on top of those at the sign-in.
- **The owner is not kept out by someone else's guesses.** Counting per account alone would let anyone who asks once a second take every attempt the wait allows: the owner's right password would answer 401 for as long as that lasts (ASVS 6.1.1). So a client that signed in to the account is counted apart (ADR 0019):
  - A registration and a sign-in answer with a `device_token`, which the client keeps and sends with its next `POST /v1/auth/login` for that account. `throttle` keeps its hash in `login_devices` for 90 days after the last sign-in that presented it.
  - A sign-in that presents the token of the account waits only for the failures made with that token. The guesses of everyone else fill another count.
  - The token is no credential: with it and without the password nothing is answered. A token of another account, or an unknown one, counts as none.
  - A password reset forgets the clients the account knew, since whoever had the old password may hold one, and makes the token of the reset link the device token of the client that used it. The frontend's page signs in with the new password and that token as `device_token`.
  - A change of password by the signed-in owner forgets them too: its client is a stranger at its next sign-in, once. A change of address takes them to the new address and leaves none under the old one, which someone else may register.
  - A client becomes known in the transaction that creates its session, so a reset that ends the session of a sign-in it raced also forgets that client.
  - `account_sign_ins_total{result, client}` counts the password sign-ins: `result` is `accepted`, `refused` (wrong email or password), `slowed` (no password was tried) or `failed`; `client` is `known` or `unknown`. It carries no address. `slowed` rising for unknown clients is someone guessing; for known ones it is owners who forgot.
- **A revocation is final.** A refresh consumes its token and then stores the next one, as two statements, and a revocation deletes the tokens it can see. So the two take turns on the user's row: storing the next token locks it `FOR SHARE` in the transaction of the insert, and every revocation (sign-out, a reused token, ending a session, a reset) locks it `FOR NO KEY UPDATE` before its delete. Whichever comes first, the refresh finds its token gone and stores nothing, or the revocation waits and deletes the new token too. A sign-in reads the password again under the same lock, in the transaction that creates its session: one that proved the old password while a reset was committing gets no session, and a reset that starts later ends the one it got. Refreshes do not wait for each other. The price is a row lock on the user per refresh, and a client that ends its other sessions in the instant between the two statements of its own refresh gets 422 `account.current_session_unknown` once.

### A forgotten password

1. `POST /v1/auth/password/forgot` takes an email and answers 204, whoever it belongs to. It only enqueues a job, so the answer and the time it takes are the same for an account and for nobody. An address gets one job every five minutes; the route is also under the auth rate limit, per client address. The jobs have a queue of their own (`public`), so a flood of requests does not delay the others.
2. The job (`account.password_reset`) looks the account up. For an address with none it ends there. Otherwise it stores a one-time token (`auth.OneTimeTokens`, in the `one_time_tokens` table, by its hash) in place of the one the account had, and mails a link to `FRONTEND_URL/reset-password#token=...`. The token is in the fragment, which a browser sends to no server.
3. The frontend's page reads the token and sends it with the new password to `POST /v1/auth/password/reset`. In one transaction the token is used up, the password replaced, the address marked verified, every refresh token of the account deleted and `account.password_changed` published. A password the policy refuses leaves the link usable.
4. The `account.password_notice` subscriber mails the owner that the password changed.

The link works once, for 30 minutes. Known limits:

- Access tokens issued before the reset work until they expire, and for those minutes they are tokens of a verified account: they reach the routes of the `verified` group. They link no provider, which checks that the session still exists.
- The address of a request is in the job's payload for as long as the queue keeps the job: 7 days by default for one that finished, and until someone removes it for one that failed. That is also true of an address with no account.
- `POST /v1/auth/register` still says when an email is taken, so the reset not saying it only protects an API whose registration does not.

The page at `FRONTEND_URL/reset-password` has to keep the token to itself: take it out of the address bar once read (`history.replaceState`), answer with `Referrer-Policy: no-referrer`, and load no third-party script. Turn click tracking off for this mail at the mail provider: a rewritten link hands the token to the provider.

### A verified email address

An account starts with an address nobody checked: `email_verified_at` is null in `GET /v1/auth/user`.

1. The `account.verify_email` subscriber reacts to `account.registered` with a link to `FRONTEND_URL/verify-email#token=...`. The token is a one-time token like a reset's, with its own purpose (`email.verify`), so neither works as the other. It lasts 24 hours.
2. The frontend's page sends the token to `POST /v1/auth/email/verify`. The route needs the session of that account: the link proves the mailbox was read and the session proves it was read by whoever knows the password. A link opened where nobody is signed in leads to the sign-in first. Someone who gets a link for an account they did not create has no session of it and verifies nothing; they take the account, if they want it, with a password reset, which also verifies the address: whoever followed that link reads the mailbox and holds the only password.
3. `POST /v1/auth/email/verification` mails a new link to the signed-in account, at most one every five minutes, and nothing to an address that is already verified.

A route that is only for verified accounts is registered on the `verified` group in `routes.go`, and answers 403 `account.email_not_verified` to the others. The address is looked up on each request, through the cache of the signed-in user when Redis is on, so a token signed before the verification works after it. `POST /v1/events/publish` is on that group.

Accounts that existed before the column have no date: they verify through the resend route, or by a password reset.

Known limits: someone who registers an address that is not theirs can have the link mailed to it again every five minutes for as long as the account stays unverified, and the auth rate limit, which is per client address, does not stop that. A link opened a second time answers 400 although the address is verified: the frontend's page reads `email_verified_at` before it shows an error. A link followed while another account is signed in answers the same 400 as an expired one, and stays good: the page offers to sign in to the account the mail names.

### A changed password or address

A stolen access token must not be enough to take an account over, so both changes ask for the current password (OWASP ASVS 7.5.1). A wrong one answers 400 `account.wrong_password`, not 401: the caller is signed in, and a client that saw a 401 would sign it out. The guesses count with the failed sign-ins of the account, so a stolen token tries passwords no faster than a stranger.

- `POST /v1/auth/password/change` replaces the password and ends every session but the caller's. The owner is told by mail (`account.password_notice`).
- `POST /v1/auth/email/change` keeps the new address as `pending_email` and has a link mailed to it (`account.email_change`), to `FRONTEND_URL/change-email#token=...`. The account keeps its address, and signs in with it, until the link is followed. An account can ask once every five minutes (429 `account.email_change_too_soon`): each request mails an address that is not the account's yet.
- `POST /v1/auth/email/change/confirm` takes the token from the signed-in account. The token says which address and the session says which account: the address is part of what the token is for, so the link mailed to one address confirms no other, and someone who only reads the new mailbox changes nothing. The address is then verified, since following the link proved it. The old address is told by mail (`account.email_notice`).

The two routes that take a password are registered on a group without `middleware.Idempotency`, and refuse an `Idempotency-Key` with 400 `account.idempotency_key_with_password`. The middleware finds a stored answer by a SHA-256 of the body, kept for a day: over a body that holds a password, that is a hash of it that can be guessed far faster than the argon2id one in `users`.

The notices carry their addresses in the event: the password notice goes to the address the account had when the password changed, also when the address changes before the mail is sent.

What a change of credential voids: a new password, by change or by reset, drops a pending change of address, which was asked for with the old one. A new address voids the reset links of the account, which were mailed to the old one.

Known limits: the link has to be opened where the account is signed in, or after a sign-in. A signed-in account can tell which addresses have an account, with `user.email_taken`, as registration already does. An account that is not verified can also ask, so anyone can have one confirmation link every five minutes mailed to an address of their choice. Confirming again with a link already used answers 400, though the address did change. Nothing ends the other sessions when the address changes. An account whose password someone else knows can have its address changed by them: the notice to the old address says so, and the way back is support, since that address no longer resets the password.

## Organizations

A user works in organizations, the tenants of the app. The `org` feature owns `organizations` and `memberships`: one membership per user and organization, with a role (`owner`, `admin`, `member`). The reasoning is in [ADR 0020](adr/0020-a-request-names-its-organization.md).

A request acts in the organization its path names. The routes under `/v1/organizations/{organization_id}` are on the group `g.tenant`, which runs `auth.Enrich(org.Handler.Enter)` after the access token is checked:

1. `Enter` reads the caller's membership in that organization, one row by primary key, on every request.
2. Without one it answers 404 `org.not_found`, the same as for an organization that does not exist.
3. With one, the principal carries the organization as its `Tenant` and the permissions of the role (ADR 0022): `organizations:write` and `members:write` from admin up, `organizations:delete` for an owner. The scopes of the credential are not touched: they say what the token or the key was issued for, and a route may ask for both.
4. The route's `api.Permissions(auth.RequirePermission, ...)` refuses a role without the permission with 403 `auth.permission_denied`, and the handler reads the organization with `org.Entered`, which returns what `Enter` checked, not from its input.

Nothing on the server remembers which organization a user is "in". A client lists the caller's organizations with `GET /v1/organizations` and switches by calling the routes of another. The role is not in the access token either, so a change of role or a removal holds at the next request.

Two rules are the service's, since they need the roles as stored. Nobody gives or takes away a role above their own: an admin manages members and admins, and only an owner makes or changes an owner (`org.role_not_allowed`). An organization always has an owner: the only one cannot leave, be removed or be demoted (`org.last_owner`). Every change to the members of an organization locks its row first, so two changes take turns and each decides on the roles the other left.

### Invitations

A member joins by invitation ([ADR 0021](adr/0021-an-invitation-is-answered-with-its-link.md)). An owner or an admin invites an address with a role, never one above their own. The address needs no account yet.

1. `POST /v1/organizations/{organization_id}/invitations` writes a row of `invitations` and enqueues `org.invitation` in the same transaction. An address has one invitation per organization: inviting it again replaces it.
2. The job issues a single-use token, stored by its hash in the invitation's row, and mails `FRONTEND_URL/invitation#token=...`. A job that runs twice mails a new link and voids the first.
3. `POST /v1/invitations/accept`, signed in, redeems the token in the transaction that creates the membership and publishes `org.invitation_accepted`. The account has the invited address and has verified it: otherwise the answer is 403 `org.invitation_for_another_address` or `org.address_not_verified`, and the link keeps working. A forwarded link lets nobody register the address and join.
4. `POST /v1/invitations/decline` needs only the token.

An invitation waits seven days. It is deleted when it is answered or revoked (`DELETE .../invitations/{invitation_id}`), and `org.purge_invitations` deletes the expired ones nightly. An organization has at most 100 waiting.

Known limits: invitation mail has no quota per account (#190); the rate limit of the API bounds it. The page of the link cannot show the organization before the answer: the mail does. Deleting an organization removes its memberships and invitations and nothing else, since no other feature has tenant data yet.

## Tracing

With `OTEL_EXPORTER_OTLP_ENDPOINT` set, each process exports OpenTelemetry traces to it; without it, nothing is traced. One trace follows a piece of work across processes:

| Step | Span | How it joins the trace |
|---|---|---|
| A request arrives | One per request, named after the route | `tracing.Middleware`; it continues a `traceparent` the caller sent |
| It runs statements | One per statement, with its text and never its arguments | `postgres.WithQueryObserver(tracing.QueryObserver)` |
| It enqueues a job or publishes an event | | The trace is written into the job's metadata |
| A worker runs the job | One per run, with the run's error | `tracing.StartJob` reads the metadata; the job's statements and calls are inside it |
| Either calls another service | One per call | `tracing.Transport` sends `traceparent` on |

Every log line written with a traced context carries `trace_id` and `span_id`, next to `request_id`.

## Real-time events

`GET /v1/events` streams server-sent events through `github.com/imlargo/sse`.

- **Authentication.** The stream authenticates itself: from the access token in the `Authorization` header, or, for a browser's `EventSource`, which cannot set one, from a ticket in `?ticket=`. The client gets the ticket from `POST /v1/events/ticket` with its access token. It is random, stored by its hash, bound to the user and to the stream, valid for 30 seconds and for one connection (`auth.Tickets`), so the URL that ends up in logs opens nothing. The route refuses an `Idempotency-Key`, which would store the ticket. An access token in the URL is refused. With `REDIS_URL` the tickets are in Redis and any replica redeems them; without it they are in the memory of one process, unless `TICKET_STORE=postgres` keeps them in the database (see Scaling notes).
- **Scope.** Each user is confined to their own `user.<id>.>` topics.
- **Expiry.** The stream ends when the access token expires, or one access-token lifetime after it was opened with a ticket; the client reconnects and resumes from its cursor. A ticket is spent by then, so a browser asks for a new one and opens a new stream with the id of the last event it received as `?last_event_id=`, which the stream reads when the `Last-Event-ID` header is absent.
- **Retention.** Events are kept for 5 minutes.
- **Replicas.** With `REDIS_URL` the events are a Redis stream: one published on a replica reaches the clients of every other, and a client that reconnects to another replica resumes from its cursor. Each replica reads the stream on one connection, whatever the number of clients. Without Redis the events stay in the memory of the process that published them (see Scaling).

## Websockets

`GET /v1/device/socket` is the websocket of a user's device, held by the `ws.Hub` of the replica it connected to (ADR 0013).

- **Authentication.** A ticket in `?ticket=`, from `POST /v1/device/ticket`, checked before the upgrade: a refusal is a problem document like any other. The tickets are of their own purpose, so one for the event stream does not open the socket.
- **One per user.** The socket's key is the user. A second device closes the first with the status 4000.
- **Expiry.** A socket is closed with the status 4001 one access-token lifetime after it opened: the ticket carries no expiry, and nothing else would end a socket after a sign-out or a password reset. The device gets a new ticket and connects again.
- **Commands.** `POST /v1/device/commands` writes `{"id", "command", "args"}` to the socket and waits five seconds for `{"id", "result"}`. The reading loop pairs the two by the id. A device that is not connected answers 422 `ws.not_connected`; one that does not reply, 503 `ws.no_reply`; and when the backplane (Redis, or Postgres) cannot be reached, 503 `ws.unavailable`.
- **Replicas.** With `REDIS_URL` each replica claims the keys of its sockets in Redis and listens on a channel of its own. A command made on another replica is published to the one that holds the socket, and the reply comes back the same way. A message is written at most once: one sent while its replica dies ends with `ws.no_reply`. Without Redis a replica reaches its own sockets only, unless `SOCKET_BACKPLANE=postgres`: the replicas then do the same through Postgres: the claims are rows of `medusa_ws_claims` and the channels are `LISTEN/NOTIFY`, on one connection per replica beside the pool ([ADR 0018](adr/0018-a-websocket-backplane-on-postgres.md)). That costs the database a write per socket at each renewal and suits hundreds of sockets, not more. The tickets that open a socket are kept in memory without Redis, so a ticket is redeemed on the replica that issued it, unless `TICKET_STORE=postgres` (see Scaling notes).
- **Liveness.** A socket is pinged every 30 seconds and dropped when it does not answer. The claims of a replica that died expire within a minute.
- **The request's deadline** does not apply: the socket keeps the values of the request's context, the request ID among them, and none of its deadline.

## Background jobs

Work that outlives a request runs in a second process, the worker (`cmd/worker`), through a job queue kept in Postgres (`postgres/queue`, ADR 0004).

```mermaid
flowchart LR
    api["api: handler -> service"] -- "write + enqueue, one transaction" --> db[("Postgres: app tables + medusa_jobs")]
    db -- "claim (SKIP LOCKED, lease)" --> worker["worker: handler per kind"]
    worker -- "succeed / retry / fail" --> db
```

- **Enqueued with its cause.** `store.Enqueue` inside `store.WithTx` adds the job in the transaction of the write, so a job exists exactly when its cause is committed.
- **One worker at a time.** A worker claims a job under a lease it renews while the handler runs. Any number of worker replicas share the queues.
- **A dead worker loses its jobs.** When a lease expires, the reaper of another worker of the same queue puts the job back, or fails it if its attempts are spent. The interrupted run counts as an attempt.
- **A worker cut off from the database stops its handlers.** After two thirds of a lease without a renewal the handler's context is canceled, before another worker can take the job.
- **A job can be canceled by its key,** waiting or running. A running one is told through its context at the next lease renewal, and is removed, not retried.
- **A handler can run in steps.** `queue.Step(ctx, name, fn)` records a step that finished in the job's row, in a write only the holder of the lease can make, and a later run of the job reads the record at its claim and skips the step. A step that finished while a deploy was stopping the worker is still recorded. `queue.StepValue` keeps what the step returned for the runs after it. The app's daily purge clears each table in a step.
- **The application is told when a job is given up,** in the transaction that fails it (`queue.WithOnGiveUp`), whether its last attempt failed or its worker died.
- **Retries.** A handler's error sends the job back after a growing wait (5 s, 10 s, 20 s... up to 10 minutes). Out of attempts (3 by default), it stays in `medusa_jobs` as `failed` with its `last_error`.
- **A kind is declared once,** as a `queue.Kind[T]` (ADR 0009): the type of its payload, its attempts, its queue and its timeout. Every process enqueues through that value, so the API, which registers no handlers, enqueues a job whose kind takes one attempt with one attempt.
- **A limit can span the workers.** Jobs enqueued with the same concurrency key (`queue.ConcurrencyKey`, or `Concurrency` in their kind) run at most `n` at once, whatever the queue and however many workers (ADR 0016). A claim passes over a key that is full, so the job waits without holding a worker; a worker that claimed a job with a key admits it under a lock of the key before it runs it, and hands it back if another worker took the last place first. Every job of the app that sends mail shares the key `mail`, four at a time.
- **At least once.** A job can run twice, so handlers are safe to repeat.
- **Told, and polling.** An enqueue of a job that is due notifies the workers (`LISTEN/NOTIFY`) in its own transaction, and an idle worker starts the job within milliseconds of the commit. Each worker listens on one connection beside its pool. The poll, every 2 seconds, is what the queue is correct by: it finds retries, delayed jobs and whatever was announced while a worker was not connected. Through PgBouncer in transaction mode a worker cannot listen and only polls, unless `queue.WithNotifyConnect` gives it a direct connection ([ADR 0017](adr/0017-an-enqueue-notifies-and-the-poll-stays.md)).
- **The request ID follows.** A job keeps the ID of the request that enqueued it, and the worker's logs carry it. From there it goes on: `httpclient` and `webhook.Signer` send it as `X-Request-ID`, and the service that receives it adopts it, so one ID joins the logs of a request, its jobs, the calls they make and the callbacks that come back. A scheduled job, which no request caused, starts an ID of its own.
- **Clock jobs** (`worker.Schedule` with a cron expression, in UTC or with `queue.TimeZone` in the zone of a place, `worker.Periodic` with an interval) are enqueued by every replica with one key per time slot, so each slot runs once. A schedule with `CatchUp` has the slot a deploy skipped made up when a worker starts.
- **Metrics.** The worker serves `/metrics`, `/health` and the profiler (`/debug/pprof/`) on `WORKER_PORT` (8001), a mux built with `admin.New`: depth and oldest age per queue, read at scrape time, and wait and run time per kind. A dashboard and alert rules for them are in `ops/` ([operations.md](operations.md)).
- **An operator's view.** With `QUEUE_ADMIN_TOKEN` set, the same port serves `queueadmin` at `/queue/`: the depth of each queue and kind, the failed jobs with their errors, the jobs that wait or run, and two actions, retrying a failed job and canceling one that has not ended. The routes are JSON behind the token as a bearer; the page at `/queue/` is static, asks for the token and keeps it for the tab. Each action is logged. The app lists jobs without their payloads, since some carry an email address; errors are listed as the handlers returned them, as the log has them, so a mail server's rejection can show the address it refused.
- **Failed jobs** are listed with `Failed` and put back with `Retry`.
- **Shutdown.** The worker stops claiming, waits `SHUTDOWN_TIMEOUT` for running jobs, and hands the rest back without spending their attempt.

**Events** (`postgres/events`, ADR 0006) ride on the same queue. Publishing enqueues one job in the writer's transaction; a worker turns it into one job per subscriber, each retried on its own.

The `account` feature publishes two events: `account.registered`, which the `account.welcome` subscriber reacts to with a welcome email and `account.verify_email` with the link that verifies the address, and `account.password_changed`, which `account.password_notice` reacts to with a notice to the owner. It enqueues two kinds of job from a request, `account.password_reset` and `account.email_verification`, and schedules one, `account.purge_sessions`. The `org` feature adds the event `org.invitation_accepted`, the job `org.invitation`, which mails an invitation, and the nightly `org.purge_invitations`.

**Mail** (`mail`) is sent from those jobs. With `MAIL_URL` the sender is an SMTP server, over STARTTLS or TLS; without it each message is written to the log and nothing is sent. A send that fails is retried by the queue, unless the server refused the message for good (an SMTP 5xx reply), which fails the job at once. A message can be sent twice when a job runs twice. What a message says is a template in `app/internal/mails`: a text file with the subject and the plain body, an optional HTML file, and a layout around both. `mail.LoadTemplates` renders each one with the sample of its declaration when the process starts, so a broken template stops the start and fails a test instead of a send. In development `/dev/mail` shows each message with its sample.

`job.Every` remains for periodic work that belongs to one process (the app has none): no overlap, failures contained, canceled and awaited on shutdown, and run by every replica.

## Shutdown

On SIGTERM, `lifecycle` runs this sequence:

0. **Leave rotation.** `/ready` answers 503 with `"draining": true` for `SHUTDOWN_DRAIN_DELAY` (0 by default, so no wait), while the server keeps serving. This lets the load balancer stop routing here before the listener closes. It comes before the budget below, so the orchestrator's grace period has to cover both.

Then, within `SHUTDOWN_TIMEOUT` (10 s by default):

1. **Drain SSE streams and websockets**, both at once. One third of the budget. Without this step, the HTTP server would wait on streams that never finish, and websockets would be cut with no close. Each socket is closed with the status 1012, so its device connects again, to a replica that stays; from then on this one answers 503 to a new socket. A device that does not answer the close in that time is cut.
2. **Stop the servers.** The HTTP server gets the remaining two thirds: in-flight requests finish and new ones are refused. Jobs registered with `lifecycle` are canceled and waited for at the same step.
3. **Close the container in reverse order:** rate limiter, then the event log, then Redis, then the Postgres pool.

`run` returns every error from these steps joined together, and the process exits non-zero if any occurred.

### Sign-in at an identity provider

People also sign in at Google, Microsoft or GitHub, each on when it has a client ID (`AUTH_GOOGLE_CLIENT_ID`...). The `auth/oidc` battery runs the flow and says who signed in; the app decides what that means for its accounts ([ADR 0012](adr/0012-sign-in-at-identity-providers.md)).

1. The frontend makes a random verifier of 43 to 128 characters, keeps it in `sessionStorage`, and sends the browser to `GET /v1/auth/providers/{provider}/start?challenge=...`, as a navigation. The challenge is the SHA-256 of the verifier in base64url without padding; `&intent=link` starts a sign-in whose code links instead of signing in. The app starts a flow (PKCE, state, nonce), keeps it for ten minutes with the challenge and the intent under the hash of a random value, sets that value as the `__Secure-signin_flow` cookie and redirects to the provider.
2. The provider sends the browser back to `GET /v1/auth/providers/{provider}/callback`, the URL registered there: `PUBLIC_URL` plus that path. The app reads the flow of the cookie, once, and the battery checks the state, exchanges the code with the PKCE verifier and verifies the ID token (signature, issuer, audience, expiry, nonce). A callback from a browser without the cookie finds no flow.
3. Who signed in is kept for one minute under the hash of a random code, and the browser is redirected to `FRONTEND_URL/auth/callback#provider=...&code=...`. A sign-in that did not complete lands there with `error=` and the code of the problem instead. No token is ever in a URL.
4. The frontend trades the code, once, with the verifier. A code is only traded with the verifier its challenge was made from, and only for the intent it was started with:
   - `POST /v1/auth/providers/exchange` signs in and answers like a login.
   - `POST /v1/auth/providers/link`, with the access token of an account whose address is verified, links the provider account to it.

   The page removes the fragment from its URL as soon as it has read it (`history.replaceState`), so nothing else on the page reads the code from the address.

Who a provider account signs in to:

- **A linked account**, found by provider and subject in `identities`: its user, whatever the email says now.
- **Not linked, with an email the provider verified:** the account with that address when its own address is verified, and the two are linked from then on; a new account when the address has none, verified and without a password.
- **Otherwise** 403 `account.provider_email_unverified` or 409 `account.provider_not_linked`: the user signs in with the password and links the provider. An account whose address nobody verified may have been registered by someone else, who would share it from then on.

The verifier is what makes a code the page's own. Someone can sign in as themselves and send a victim's browser to the landing URL with their code: the victim's page did not start that sign-in, has no verifier for it, and neither signs in to the other person's account nor links the other person's provider account to its own. A frontend that lands with a code and holds no verifier drops the code.

Linking needs the session itself, not only its access token: the token outlives a password reset by a few minutes, and a link made with it would outlive the reset. The owner is told by mail when a provider is linked to an account that existed (`account.provider_notice`).

A password reset removes the provider links of the account with its sessions: whoever knew the old password may have linked an account of their own. A provider account whose verified email is the account's is linked again by its next sign-in; any other is linked again from the account.

The causes of a sign-in that did not complete are logged, at warn for what a client or an attacker causes (a state, a nonce or a signature that does not verify) and at error for a provider that is down.

Known limits: nothing lists or removes the providers of an account yet. An account created at a provider has no password until it resets one, so the changes that ask for the current password answer `account.wrong_password` for it. Without Redis the flow and the code live in one process, so several replicas need Redis for this, or `TICKET_STORE=postgres`. A provider whose configuration cannot be read answers `oidc.provider_unavailable` to the sign-ins made meanwhile, and the API starts without it. Microsoft is one tenant, and its email counts as verified only with the optional claim `xms_edov`. A second sign-in started in another tab of the same browser replaces the cookie of the first, whose callback then answers `oidc.invalid_callback`. Without Redis each `start` keeps one entry in memory for ten minutes, or a row until the purge with `TICKET_STORE=postgres`.

## Configuration

All configuration comes from environment variables, optionally loaded from a `.env` file that never overrides real variables.

- The full list with defaults is in `app/.env.example`.
- Only `DATABASE_URL` and one of `JWT_SECRET` and `JWT_PRIVATE_KEYS` are required.
- Production (`APP_ENV=production`) also enables:
  - Gin release mode
  - docs off by default
  - a JWT secret of at least 32 characters, when there is one
  - `MAIL_URL` required, in staging too, because without it mail is written to the log, reset links included
  - `FRONTEND_URL` required as an https URL, in staging too: the links in a mail carry tokens
  - `PUBLIC_URL` as an https URL with no path when a sign-in provider is configured, in staging too: the cookie of a sign-in and the provider's code travel to it
  - no statement logging

## Deployment

```mermaid
flowchart LR
    build["docker build -f app/Dockerfile . (root context)"] --> image["distroless image: api + worker + migrate"]
    image --> migrate["run migrate (one job)"]
    migrate --> api["start api replicas"]
    migrate --> workers["start worker replicas"]
```

- **One image, three binaries.** `migrate` runs with `--entrypoint /usr/local/bin/migrate` before the new version starts, never from each replica: it applies the migrations and installs the tables of the queue and of the stored `Idempotency-Key` answers. The worker runs from the same image with `--entrypoint /usr/local/bin/worker`.
- **Build context.** The image builds from the repository root because the app compiles against the Medusa module next to it.
- **Container defaults.** The container listens on `0.0.0.0:8000` and runs as a non-root user.

## Scaling notes

A few pieces of state live inside each process. They are fine for one replica and need attention before running several:

- **Rate limiter counters** are per replica without `REDIS_URL`: N replicas allow N times the configured rate. With it, the replicas report their demand to Redis every second and each hands out its share, so the total holds. Redis is not asked on a request, and when it stops answering each replica limits on its own again.
- **`job.Every` jobs** run on every replica. Queue jobs do not: they are claimed by one worker.
- **SSE events** are in memory without `REDIS_URL`: an event published on one replica does not reach a client connected to another. With it they are shared (see Real-time events).
- **Websockets** are reachable only from their own replica without `REDIS_URL`: a command for a device connected to another replica answers 422 `ws.not_connected`. With it every replica reaches them (see Websockets).
- **Tickets and sign-ins in progress** (the single-use tickets that open a stream or a socket, and the flow and the code of a sign-in at an identity provider) are in memory without `REDIS_URL`: the request that redeems one has to reach the replica that issued it. With Redis they are shared. Without it, `TICKET_STORE=postgres` keeps them in `medusa_one_time`, under the hash of their key, and any replica redeems them: a write and a delete per ticket, and a purge every 15 minutes of those nobody used (`onetime.purge`).
- **Several replicas without Redis** share, with `SOCKET_BACKPLANE=postgres` and `TICKET_STORE=postgres`: the websockets, their tickets, the sign-ins at identity providers, and everything that was already in Postgres (jobs, events as an outbox, idempotency keys, the count of failed sign-ins). They do not share the event stream (SSE), whose log is per process, the rate limiter's counters, or the cache of the signed-in user, which is off.
- **Readiness** checks the database. A database blip therefore takes every replica out of rotation at once.
