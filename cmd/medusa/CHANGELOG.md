# Changelog

All notable changes to `github.com/imlargo/medusa/cmd/medusa`, the `medusa` command. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may change what a command writes.

## [Unreleased]

### Added

- `medusa gen auth [-dir path]` writes the storage of the `auth` battery into an application: the features `session` (refresh tokens, the `auth.RefreshStore`), `token` (one-time tokens for a password reset or an email verification, the `auth.OneTimeTokenStore`) and `identity` (the accounts of sign-in providers), each with its migrations, its sqlc queries and its repository, under `internal/`. The import paths are the application's, and the migrations are stamped with the time they are generated at, so an application that is already deployed can apply them.
- It only creates. A file the application already has is left as it is and reported as unchanged or kept; running it again writes what is missing.
- What it writes is the example app's own code: a test fails when the two differ.
