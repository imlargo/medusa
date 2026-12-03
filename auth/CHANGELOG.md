# Changelog

All notable changes to `github.com/imlargo/medusa/auth`. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may break the API.

## [Unreleased]

### Added

- `OneTimeTokens`: the tokens that travel in a link mailed to someone, such as a password reset, the verification of an address or an invitation. `NewOneTimeTokens(store, purpose, ttl)`, `Issue(ctx, subject)` returns the token to mail, and `Redeem(ctx, token)` returns the subject it was issued to, once. A token is random (130 bits) and stored by a hash that includes its purpose, so a token of one purpose does nothing for another. A subject has one token per purpose: issuing a new one voids the one before. A token that is unknown, expired, used or replaced is `ErrInvalidOneTimeToken` (400 `auth.invalid_one_time_token`).
- `OneTimeTokenStore`, the two methods an application implements on its own database (`Replace`, `Take`), so that issuing and redeeming join the transaction of the writes around them. `Take` answers `ErrOneTimeTokenNotFound` for a hash it does not hold.

## [0.5.0] - 2026-12-03

### Added

- `Tickets`: single-use tickets for a connection that cannot send a credential in a header, as a browser's `EventSource` or `WebSocket` cannot. `NewTickets(store, purpose, ttl)`, `Issue(ctx, principal)` on an authenticated route, and `Redeem(ctx, ticket)` when the connection opens: it returns the principal the ticket was issued to, once. A ticket only opens what it was issued for: the purpose is part of the key it is stored under. `Issue` refuses a principal that authenticated with a ticket. `Tickets` is an `Authenticator` that reads the `ticket` query parameter. A ticket is random (130 bits), stored by its hash, and one that is unknown, expired or already used is `ErrInvalidTicket` (401 `auth.invalid_ticket`). `DefaultTicketTTL` is 30 seconds. `Issue` returns a `Ticket` (`Value`, `ExpiresAt`). The principal `Redeem` returns has `MethodTicket` as its `Method`. As an `Authenticator`, `Tickets` reads the ticket from the query parameter `TicketParam` (`ticket`); a request without it is `ErrNoCredentials`, and a ticket that is unknown, used or expired is `ErrInvalidTicket` (401 `auth.invalid_ticket`).
- `TicketStore`, the two methods a store implements with standard types only, and `NewMemoryTicketStore` for a single process. The `redis` battery's `OneTime` is the store for several replicas.

## [0.4.0] - 2026-11-29

### Added

- `auth.AsBearer(prefix)`, an option of `APIKeys`: the key is also read from `Authorization: Bearer`. With a prefix, only bearer tokens that start with it are looked up as keys, so API keys and JWTs can share a route.

## [0.3.0] - 2026-11-28

### Added

- `auth/password`: `Hasher` hashes with argon2id (OWASP's parameters, PHC format) and applies NIST's policy: 12 to 128 characters, no composition rules, and an optional breach check (`WithBreachCheck`). `Verify` also reads bcrypt hashes and says when a hash should be replaced, so an application moves to argon2id one sign-in at a time. With no hash it does the work of a comparison, so sign-in timing does not reveal which accounts exist.

## [0.2.0] - 2026-11-28

### Added

- `Principal`: who a request acts for (kind, subject, tenant, scopes, method), carried in the request's `context.Context`. `PrincipalFrom(ctx)` and `SubjectFrom[S](ctx)` read it anywhere, and `WithPrincipal` sets it where there is no request.
- `Authenticator`, and `Middleware(authenticators...)` trying several in order. `*JWT[S]` is one; `APIKeys(lookup)` authenticates one key per client by its hash (`HashAPIKey`).
- `Enrich`: completes the principal per request with what the application reads then, such as the tenant and its scopes.
- `Require(scopes...)`: answers 403 `auth.insufficient_scope` without them.
- `WithScopes` and `WithTenant` for `Sign`; `Claims` has `Scopes` and `Tenant`.
- `Principal.Metadata` and `PrincipalFromMetadata`, to carry who caused a job into its handler.
- `Refresher`: opaque refresh tokens stored by their hash, rotated on every use, with the whole session revoked when a used token comes back (RFC 9700). `Issue`, `Rotate`, `Revoke`, over a `RefreshStore` the application implements; a refused token is `auth.invalid_refresh_token`. `WithReuseGrace` serves a token presented again within a window, for clients that refresh from several requests at once.

### Changed

- **Breaking:** `SubjectFrom` takes a `context.Context` and reads the principal from it. Passing a handler's `*medusa.Context` still works.
- **Breaking:** a request whose `Authorization` header uses a scheme other than Bearer answers `auth.missing_credentials`, no longer `auth.malformed_credentials`: another authenticator may read that scheme.

## [0.1.1] - 2026-11-04

### Fixed

- `auth` requires the released core `github.com/imlargo/medusa v0.1.0`. `v0.1.0` required a core version that does not exist and is retracted: use `v0.1.1`.

## [0.1.0] - 2026-11-04 [RETRACTED]

### Added

- `JWT[S]`: HS256 tokens with a typed subject (`int64` or `string`) in the standard `sub` claim and an optional issuer.
- `Middleware` requires a valid bearer token and answers `auth.invalid_token` otherwise; `SubjectFrom[S]` reads the subject in a handler.

[Unreleased]: https://github.com/imlargo/medusa/compare/auth/v0.5.0...HEAD
[0.5.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.5.0
[0.4.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.4.0
[0.3.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.3.0
[0.2.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.2.0
[0.1.1]: https://github.com/imlargo/medusa/releases/tag/auth/v0.1.1
[0.1.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.1.0
