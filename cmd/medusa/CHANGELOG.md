# Changelog

All notable changes to `github.com/imlargo/medusa/cmd/medusa`, the `medusa` command. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may change what a command writes.

## [Unreleased]

## [0.1.0] - 2026-12-03

### Added

- `medusa gen auth [-dir path]` writes the storage of the `auth` battery into an application: the features `session` (refresh tokens, the `auth.RefreshStore`), `token` (the tokens of a password reset or an email verification, the `auth.OneTimeTokenStore`; the users table and its verified column stay the application's) and `identity` (the accounts of sign-in providers), each with its migrations, its sqlc queries and its repository, under `internal/`. The import paths are the application's, and the migrations are stamped with the time they are generated at, or after the application's newest migration when that one is dated later, so an application that is already deployed can apply them. The files need `auth` v0.6.0 and `postgres` v0.8.0 or later.
- It only creates. A file the application already has is left as it is and reported as unchanged or kept; running it again writes what is missing.
- What it writes is the example app's own code: a test fails when the two differ.

[Unreleased]: https://github.com/imlargo/medusa/compare/cmd/medusa/v0.1.0...HEAD
[0.1.0]: https://github.com/imlargo/medusa/releases/tag/cmd/medusa/v0.1.0
