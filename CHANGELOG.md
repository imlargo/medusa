# Changelog

All notable changes to the Medusa core (`github.com/imlargo/medusa`). Each battery keeps its own changelog in its directory. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while Medusa is `v0`, a minor version may break the API.

## [Unreleased]

## [0.9.0] - 2026-12-03

### Added

- `health.WithGrace(d)`, an option of `health.New`: a check that starts failing is reported as `degraded` and the instance stays ready until it has failed at every probe for `d`; the first probe at which it passes makes it healthy again. A check that has never passed gets no grace, and a probe its caller canceled starts none. Without it one failed ping of a shared database takes every replica out of the load balancer at once. `health.StatusDegraded` is the new status of a check in the `/ready` body; the status of the report is still `healthy` or `unhealthy`. `health.New` takes options after its timeout: a call with the timeout alone is unchanged.
- `admin`: a mux for a listener of its own, apart from the API's clients. `admin.New(logger, opts...)` serves `GET /health`, and with `WithHealth(service)` `GET /ready`, with `WithMetrics(handler)` `GET /metrics`, and with `WithPprof()` the profiler under `/debug/pprof/` (the list, the runtime's profiles, a CPU profile and a trace for `?seconds=`, written on `runtime/pprof` so that nothing is registered on `http.DefaultServeMux`). A check is logged when its status changes, not at every probe. It returns the `*http.ServeMux`, so a process adds its own routes. It asks for no credential: the port is the boundary.

### Fixed

- `httpserver.Server.Stop` closes the connections that are still open when its shutdown timeout ends, which cancels the context of their requests. Before, it returned the timeout and left those handlers running until the process exited, while its log line said the connections were closed.

## [0.8.1] - 2026-12-03

### Fixed

- `middleware.Metrics` skips websocket upgrades, as it already skipped server-sent event streams. A socket that stayed open for hours was recorded as one request of that duration, in the latency of the route that opened it.

## [0.8.0] - 2026-12-03

### Added

- `httpclient/httpclienttest`: an `http.RoundTripper` for tests. `New(t)`, then `Respond("GET /v1/users/{id}", responses...)` with the patterns of `http.ServeMux`; responses are given in order and the last one repeats, so a test can put a service down and bring it back. A `Response` has a `Status`, a `Header`, a `Body` or an `Err` for a connection that fails, and `JSON(status, value)` builds one. `Requests()` returns what was sent, as `Request` values. A request nothing was set for fails the test instead of answering 404.
- `httpclient.WithSSRFGuard(opts...)`: the client refuses to connect to an address that is not public (loopback, private, carrier-grade NAT, link-local with the cloud metadata address, unique local IPv6, multicast, reserved, anything outside IPv6's global unicast space, and the IPv4-mapped, NAT64 and 6to4 forms of all of them). The address is checked in the dialer, after the name is resolved, on every connection, so a redirect or a DNS answer that changes between a check and the request does not get through. `httpclient.AllowNetworks` lists networks that stay reachable, and `httpclient.DenyNetworks` public ones that are the deployment's own. A refused request fails with `httpclient.ErrAddressNotAllowed`, is not retried, and is not an application error: unhandled it is a 500.
- `httpclient.GuardedTransport(opts...)`: the guarded `*http.Transport`, for a client that wraps its transport (`WithTransport(tracing.Transport(httpclient.GuardedTransport()))`). It ignores the proxy of the environment, because through a proxy the dialer sees the proxy's address. `New` panics on `WithSSRFGuard` together with `WithTransport`.
- `httpclient.WithBreaker(httpclient.Breaker{Failures, Cooldown, OnStateChange})`: a circuit breaker per client. After `Failures` requests in a row have failed (5 by default) every call fails at once with `ErrUnavailable`, caused by `httpclient.ErrBreakerOpen`, and nothing is sent. After `Cooldown` (30 seconds by default) one request goes through: its success closes the breaker, its failure keeps it open for another `Cooldown`. A request fails, for the breaker, when the service could not be reached, did not answer in time (the client's timeout or the deadline of the call's context), or answered with a 5xx among the statuses of `WithRetryOn`. A 2xx or a status outside `WithRetryOn` counts as a success. A call its caller canceled, a 429 and a redirect refused with an error count as neither. Each attempt of a retried call is one request, and a call stops retrying, without waiting, when the breaker opens. `OnStateChange` receives each change in order, as `httpclient.BreakerState` values (`closed`, `open`, `half_open`). A job that calls through a breaker needs attempts that outlast `Cooldown`. The defaults are `DefaultBreakerFailures` and `DefaultBreakerCooldown`; `WithBreaker` panics on a negative value.

## [0.7.0] - 2026-11-30

### Added

- `middleware.Idempotency(store, caller)`: a request sent with an `Idempotency-Key` header runs once, and the same key sent again gets the first answer, marked `Idempotency-Replayed: true`. Only a success is kept; a refused or failed request frees its key. The same key with another request answers 422 `request.idempotency_key_reused`, and a second request while the first runs answers 409 `request.idempotency_in_progress`. Keys are kept apart per caller.
- `middleware.IdempotencyStore`, the interface a store implements with standard types only. `postgres/idempotency` is one.

## [0.6.0] - 2026-11-29

### Changed

- `webhook`: `Signer.NewRequest` refuses a URL that is not an absolute `http` or `https` one, with `webhook.ErrInvalidURL`. Before, it built a request that failed when sent.

### Fixed

- `webhook`: `Signer.NewRequest` returned an error that quoted the whole URL, query string included, when the URL did not parse. It now returns `webhook.ErrInvalidURL`, which says nothing of the URL.

### Added

- `webhook.ErrInvalidURL`.

## [0.5.0] - 2026-11-29

### Changed

- `httpclient`: a 500 from the service called is now retried, for requests that are safe to repeat, and reported as `ErrUnavailable` like 502, 503 and 504. Before, it was returned as a `*StatusError` alone. To keep that, build the client with `httpclient.WithRetryOn(429, 502, 503, 504)`.
- `httpclient`: `StatusError.URL` no longer has the query string.

### Fixed

- `httpclient`: errors carried the full URL of the request, query string included, which for a presigned URL is its credential. They now name the scheme, host and path only.

### Added

- `httpclient.WithNoRedirects` returns a 3xx as a `*StatusError` instead of following it, and `httpclient.WithCheckRedirect` decides for each redirect.
- `httpclient.WithRetryOn` sets the statuses that are retried and reported as `ErrUnavailable`; `httpclient.DefaultRetryOn` is the default set.
- `apperr.ResourceExhausted` declares a quota or rate-limit error, which answers 429. `apperr.TooLarge` and `apperr.Unavailable` complete the constructors: every kind a business rule can pick now has one.

## [0.4.0] - 2026-11-28

### Added

- `flags`: feature flags that are on for everyone, for a stable percentage of keys or for a list of keys. They are read from a loader, kept in memory and refreshed in the background; a loader that fails leaves the last values in use.

## [0.3.0] - 2026-11-28

### Changed

- `WriteError` records the whole application error (code, message and cause) in Gin's error list, and does so for every 5xx, where it recorded only the cause and only when there was one. The access log's `error` field reads `code: message: cause`.

### Added

- `webhook`: signing and verification of webhooks and callbacks between services, on the Standard Webhooks scheme (`Signer`, `Verifier` with a replay tolerance and several secrets for rotation), and `HMAC` for a provider that signs the body into one header. A refused message is `webhook.invalid_signature`.
- `middleware.ReportErrors`: a hook called for every error behind a 5xx response, for an error tracker. A recovered panic is a `*middleware.PanicError` carrying its stack.
- `metrics.NewJobs`: Prometheus metrics for background jobs. `ObserveRun` records how long a job waited and ran and how it ended; the queues' depth, failed count and oldest ready age are read at scrape time through a function, so the package depends on no queue.

## [0.2.0] - 2026-11-27

### Added

- `httpclient`: an outbound HTTP client with a timeout per attempt, a cap on the response body, retries with backoff for idempotent requests (honoring `Retry-After`), and the request ID sent on every call. A status outside 2xx is a `*StatusError`; an unreachable or overloaded service is `ErrUnavailable` (`upstream.unavailable`, 503).

## [0.1.0] - 2026-11-04

The first release of Medusa as a toolkit. `v0.0.1` was an application template; it is not an earlier version of this API.

### Added

- `medusa`: `Context` on Gin, typed handler adapters (`Handle`, `HandleCreate`, `HandleGet`, `HandleUpdate`, `HandleDelete`), binding with validation errors named by the client's field names, pagination and sorting limited to allowed fields, success writers, and `WriteError`.
- `apperr`: application errors with a kind, a stable `domain.rule` code and a client-safe message, independent of HTTP, plus `Declared` to build an API's error catalog.
- `httperr`: kinds to HTTP statuses, and errors rendered as RFC 9457 problem details.
- `middleware`:
  - `RequestID` (carried in the request context);
  - `SecureHeaders`;
  - `Recover`;
  - `Timeout`;
  - `CORS`;
  - `BodyLimit`;
  - `Metrics`;
  - `RateLimit`;
  - `APIKey` and `BearerAPIKey`.
- `LogHandler`: adds `request_id` to every log line written with a request's context.
- `health`: readiness checks as functions, `/health` and `/ready` handlers, and `Drain` to leave the load balancer's rotation before shutdown. Check errors stay out of the public response.
- `httpserver`: serves any `http.Handler` with read, write, idle and header timeouts and graceful shutdown.
- `lifecycle`: runs servers and hooks, and stops them on SIGINT or SIGTERM.
- `job`: periodic background work owned by `lifecycle`.
- `metrics`: Prometheus HTTP metrics on an injected registry.

[Unreleased]: https://github.com/imlargo/medusa/compare/v0.9.0...HEAD
[0.9.0]: https://github.com/imlargo/medusa/releases/tag/v0.9.0
[0.8.1]: https://github.com/imlargo/medusa/releases/tag/v0.8.1
[0.8.0]: https://github.com/imlargo/medusa/releases/tag/v0.8.0
[0.7.0]: https://github.com/imlargo/medusa/releases/tag/v0.7.0
[0.6.0]: https://github.com/imlargo/medusa/releases/tag/v0.6.0
[0.5.0]: https://github.com/imlargo/medusa/releases/tag/v0.5.0
[0.4.0]: https://github.com/imlargo/medusa/releases/tag/v0.4.0
[0.3.0]: https://github.com/imlargo/medusa/releases/tag/v0.3.0
[0.2.0]: https://github.com/imlargo/medusa/releases/tag/v0.2.0
[0.1.0]: https://github.com/imlargo/medusa/releases/tag/v0.1.0
