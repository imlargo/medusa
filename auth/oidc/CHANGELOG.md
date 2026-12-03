# Changelog

All notable changes to `github.com/imlargo/medusa/auth/oidc`. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may break the API.

## [Unreleased]

### Added

- Sign-in at an identity provider, with the authorization code flow, PKCE (S256), a state and a nonce. `Provider.Begin()` returns the URL to send the browser to and the `Flow` to keep; `Provider.Finish(ctx, flow, query)` checks the callback against the flow, exchanges the code, verifies the ID token (signature, issuer, audience, expiry, nonce) and returns an `Identity`: provider, subject, email, whether the provider verified the email, and name.
- Providers: `New(ctx, name, issuer, cfg)` for any OpenID Connect issuer, by discovery; `Google(ctx, cfg)`; `Microsoft(ctx, tenant, cfg)` for one Entra tenant, where an email counts as verified only with the `xms_edov` claim; `GitHub(cfg)` over OAuth2, with the account's primary address when GitHub verified it.
- Errors, declared with `apperr`: `ErrInvalidCallback` (400 `oidc.invalid_callback`), `ErrSignInRefused` (403 `oidc.sign_in_refused`), `ErrSignInFailed` (401 `oidc.sign_in_failed`) and `ErrProviderUnavailable` (503 `oidc.provider_unavailable`).
- `WithHTTPClient` replaces the client the provider is called with. The default has a timeout of 10 seconds.
