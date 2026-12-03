# Changelog

All notable changes to `github.com/imlargo/medusa/auth`. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may break the API.

## [Unreleased]

### Added

- Permissions, for what a member's role allows in a tenant, apart from the scopes of the credential. `Principal.Permissions` is filled per request by the application's `Enrich`, from the role it reads then.
- `RequirePermission(permissions...)` guards a route and answers 403 `auth.permission_denied` (`ErrPermissionDenied`). It panics without a permission.
- `Can(ctx, permission)` and `Principal.Can` ask inside a handler or a service.
- Scopes stay what the credential may do. A route that asks for both refuses a credential limited to another scope whatever its owner's role is; a route that asks only for a permission is open to every credential of the member.
- `Principal.Metadata` and a ticket leave permissions out: work that runs later decides again, and a stream opened with a ticket has none.

## [0.6.0] - 2026-12-03

### Added

- Sessions have an identifier. `Refresher.Start(ctx, subject)` and `Refresher.Renew(ctx, token)` return a `Grant`: the subject, the refresh token and `Session`, the same for every token rotated from one sign-in (the `Family` of the stored tokens). `Issue` and `Rotate` stay, as the same calls without the session: new code uses `Start` and `Renew`.
- `WithSession(id)`: a `SignOption` that puts the session in the token's `sid` claim. `Claims.Session` and `Principal.Session` read it back, so a request says which of the user's sessions it comes from, which listing sessions and "sign out everywhere else" need.
- `OneTimeTokens.Void(ctx, subject)` makes the token a subject holds stop working without issuing another, for when what its link would allow stops being true before it is used. It stores a token nobody is given in its place, so it writes even when the subject held none.
- A `RefreshStore` may answer `ErrRefreshTokenNotFound` from `Create` for a token whose parent it no longer holds. `Renew` and `Rotate` then fail with `ErrInvalidRefreshToken`: a session revoked while its refresh was in flight gets no new token. A store that never returns it behaves as before.
- Key pairs. `NewJWTWithKeys[S](keys, opts...)` returns a `JWT` that holds several `SigningKey` values: the first signs and every one verifies. `Ed25519Key(private)` is a key pair: its tokens are EdDSA and carry the key's ID in `kid`, the RFC 7638 thumbprint of the public key (`SigningKey.ID()`). `ParseKeys(pem)` reads Ed25519 private keys from PKCS #8 PEM blocks, in order (`openssl genpkey -algorithm ed25519`). To rotate, one deploy per step: add the new key last, move it first, remove the old one after its last token expired.
- `JWT.JWKS()`: an `http.Handler` that serves the public keys as a JSON Web Key Set, for `/.well-known/jwks.json`, cacheable for five minutes. A secret is never in it.
- `Verifier[S]`, from `NewVerifier[S](jwksURL, issuer, opts...)`: validates the tokens someone else signs (another service, an identity provider) with the keys they publish, and is an `Authenticator`. `Parse(ctx, token)` requires the issuer, an expiry, a `kid` of the set and an allowed `Algorithm`: `EdDSA` by default, `ES256` and `RS256` (2048 bits or more) with `WithAlgorithms`. `WithAudience` requires the `aud` claim, and `WithClockSkew` replaces the 30 seconds (`DefaultClockSkew`) the two clocks may differ by.
- The verifier's key set is fetched at the first token, kept for `DefaultKeySetTTL` (`WithKeySetTTL`), and fetched again for a `kid` it does not have at most once per `DefaultKeySetRefetchInterval` (`WithKeySetRefetchInterval`). A fetch that fails or returns no key leaves the keys held in use. `WithKeySetClient` takes any `HTTPClient`, such as the core's `*httpclient.Client`. Until a first key set is held, tokens fail with `ErrKeySetUnavailable` (503 `auth.key_set_unavailable`), and not with `ErrInvalidToken`, which tells a client to sign in again.
- `ForAudience(audiences...)`: a `SignOption` that names who a token is for, which a `Verifier` built with `WithAudience` requires.
- `SecretKey(secret)`: the shared secret of `NewJWT` as a `SigningKey`, for the move below.
- `OneTimeTokens`: the tokens that travel in a link mailed to someone, such as a password reset, the verification of an address or an invitation. `NewOneTimeTokens(store, purpose, ttl)`, `Issue(ctx, subject)` returns the token to mail, and `Redeem(ctx, token)` returns the subject it was issued to, once. A token is random (130 bits) and stored by a hash that includes its purpose, so a token of one purpose does nothing for another. A subject has one token per purpose: issuing a new one voids the one before. A token that is unknown, expired, used or replaced is `ErrInvalidOneTimeToken` (400 `auth.invalid_one_time_token`).
- `OneTimeTokenStore`, the two methods an application implements on its own database (`Replace`, `Take`), so that issuing and redeeming join the transaction of the writes around them. `Take` answers `ErrOneTimeTokenNotFound` for a hash it does not hold.

### Changed

- `NewJWT(secret)` is now `NewJWTWithKeys` with one `SecretKey`. Its tokens are the same HS256 tokens, with no `kid`, and it accepts the same ones.

### Moving from a secret to key pairs

Nothing has to change: `NewJWT` stays. To stop sharing a secret with the services that verify tokens, and to be able to rotate:

1. Generate a key (`openssl genpkey -algorithm ed25519`) and deploy `NewJWTWithKeys[S]([]auth.SigningKey{auth.SecretKey(secret), key})`. Tokens are still HS256; every replica now also accepts the key's.
2. Deploy with the key first: `{key, auth.SecretKey(secret)}`. Tokens are EdDSA, and the HS256 ones still in use are accepted.
3. Once the last HS256 token has expired, deploy `{key}` and delete the secret.

A service that only verifies, with `NewJWT(secret)`, has to accept both kinds of token while the issuer moves. Before step 2, deploy it with an authenticator that tries a `Verifier` on the issuer's `JWKS()` URL and falls back to the secret, as the documentation of `Verifier` shows; after step 3, leave the `Verifier` alone and delete the secret there too. The issuer needs `WithIssuer` for this: a `Verifier` refuses tokens with no issuer.

Steps 1 and 2 can be one deploy when clients can take a 401 and refresh: during it, a replica still on the old version refuses the tokens the new ones sign.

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

[Unreleased]: https://github.com/imlargo/medusa/compare/auth/v0.6.0...HEAD
[0.6.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.6.0
[0.5.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.5.0
[0.4.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.4.0
[0.3.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.3.0
[0.2.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.2.0
[0.1.1]: https://github.com/imlargo/medusa/releases/tag/auth/v0.1.1
[0.1.0]: https://github.com/imlargo/medusa/releases/tag/auth/v0.1.0
