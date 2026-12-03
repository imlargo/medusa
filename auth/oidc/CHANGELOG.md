# Changelog

All notable changes to `github.com/imlargo/medusa/auth/oidc`. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may break the API.

## [Unreleased]

## [0.1.0] - 2026-12-03

### Added

- Sign-in at an identity provider, with the authorization code flow, PKCE (S256), a state and a nonce. `Provider.Begin(ctx)` returns the URL to send the browser to and the `Flow` to keep; `Provider.Finish(ctx, flow, query)` checks the callback against the flow, exchanges the code, verifies the ID token (signature, issuer, audience, expiry, nonce) and returns an `Identity`. The `Flow` names its provider, and `Finish` refuses the flow of another one. It returns an `Identity`: provider, subject, email, whether the provider verified the email, and name.
- Providers: `New(name, issuer, cfg)` for any OpenID Connect issuer; `Google(cfg)`; `Microsoft(tenant, cfg)` for one Entra tenant, named by its ID (a GUID: a domain or a shared endpoint is refused, since Entra names the issuer by the ID), where an email counts as verified only with the `xms_edov` claim; `GitHub(cfg)` over OAuth2, with the account's primary address when GitHub verified it.
- Building a provider calls nobody: an issuer's configuration is discovered at the first sign-in and tried again after a failure, so an issuer that is down fails the sign-ins made meanwhile and not the start of the process.
- Errors, declared with `apperr`: `ErrInvalidCallback` (400 `oidc.invalid_callback`), `ErrSignInRefused` (403 `oidc.sign_in_refused`), `ErrSignInFailed` (401 `oidc.sign_in_failed`) and `ErrProviderUnavailable` (503 `oidc.provider_unavailable`), which is also a provider that answers that it failed (`server_error`, `temporarily_unavailable`, a 5xx from its token endpoint).
- `WithHTTPClient` replaces the client the provider is called with. The default has a timeout of 10 seconds.
- `oidctest`: an OpenID Connect issuer on a local server for tests. `New(t)`, `SignIn(redirectURL, user)` and `Decline(redirectURL)` play the user, `ForgeSignatures()` and `User.Claims` make tokens that must not verify.

[Unreleased]: https://github.com/imlargo/medusa/compare/auth/oidc/v0.1.0...HEAD
[0.1.0]: https://github.com/imlargo/medusa/releases/tag/auth/oidc/v0.1.0
