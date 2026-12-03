# Changelog

All notable changes to `github.com/imlargo/medusa/redis`. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may break the API.

## [Unreleased]

## [0.3.0] - 2026-12-03

### Added

- `Backplane`, from `NewBackplane(client, prefix)`: what the websocket hubs of several replicas share, so that a message for a connection reaches the replica that holds it. It keeps who holds each key (`Claim`, `Renew`, `Release`, `Locate`), as keys that expire, and a pub/sub channel per replica (`Publish`, `Subscribe`). It has the methods of the `ws` battery's `Backplane` and does not import it. It needs Redis 6.2 or later.

## [0.2.0] - 2026-12-03

### Added

- `OneTime`: values that are read once. `NewOneTime(client, prefix)` builds one, `Put(ctx, key, value, ttl)` stores a value, and refuses a ttl that is not positive, and `Take(ctx, key)` returns and removes it in one step (`GETDEL`, Redis 6.2 or later), so of two readers only one gets it. It has the methods of the `auth` battery's `TicketStore`, for tickets every replica can redeem.

## [0.1.0] - 2026-11-30

### Added

- `Open` returns a go-redis client for a `redis://` or `rediss://` URL after checking that the server answers. `WithDB`, `WithPoolSize` and `WithTimeouts` tune it. No error quotes the URL.
- `Check` is a health check that pings the server.
- `Cache[T]`: values of one type stored as JSON under a prefix, each for the same time. `Get`, `Set`, `Delete`, and `Remember`, which loads a missing value once for the concurrent callers of a process and still answers when Redis is down.
- `Publish` and `Subscribe`: messages to every replica subscribed at that moment. A `Subscriber` starts and stops with the application's lifecycle.
- `redistest`: a client for tests on `TEST_REDIS_URL`, and a prefix per test.

[Unreleased]: https://github.com/imlargo/medusa/compare/redis/v0.3.0...HEAD
[0.3.0]: https://github.com/imlargo/medusa/releases/tag/redis/v0.3.0
[0.2.0]: https://github.com/imlargo/medusa/releases/tag/redis/v0.2.0
[0.1.0]: https://github.com/imlargo/medusa/releases/tag/redis/v0.1.0
