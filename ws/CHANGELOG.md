# Changelog

All notable changes to `github.com/imlargo/medusa/ws`. The format follows [Keep a Changelog](https://keepachangelog.com), and versions follow [SemVer](https://semver.org): while it is `v0`, a minor version may break the API.

## [Unreleased]

### Added

- `Hub`, from `NewHub(logger, opts...)`: the websockets of one replica, each under a key the application chooses. `Hub.Serve(w, r, key, handle)` upgrades a request and runs `handle`, the application's reading loop, until the connection ends. A key has one connection: opening another closes the one before with `StatusReplaced` (4000).
- `Hub.Send(ctx, key, data)` writes a text message to the connection of a key, and `Hub.Request(ctx, key, id, data)` also waits for the client's reply, which the reading loop hands over with `Conn.Resolve(id, reply)`. Both work from any replica when the hubs share a `Backplane` (`WithBackplane`). `Hub.Connected(ctx, key)` says whether a key has a connection anywhere, and `Hub.Len()` how many this replica holds.
- `Conn`: `Read`, `Write`, `Resolve`, `Close` and `Key`. The context of `handle` keeps the values of the request's context and none of its deadline.
- `Backplane`: the interface the hubs of several replicas share, a registry of which replica holds a key and a channel per replica. The `redis` battery has one; `wstest.NewBackplane()` is one in memory for tests.
- The hub is a `lifecycle.Server` (`Start`, `Stop`). `Hub.Drain(ctx)` closes every connection with the status 1012 so its client connects again, and from then on `Serve` answers 503: it goes in a stop hook that runs before the HTTP server stops.
- Connections are pinged every `DefaultPingInterval` (`WithPingInterval`) and dropped when they do not answer. `WithOrigins` lists the pages that may open a connection, `WithReadLimit` the largest message a client may send, and `WithRequestTimeout` how long `Send` and `Request` wait when their context has no deadline.
- Errors, declared with `apperr`: `ErrNotConnected` (422 `ws.not_connected`), `ErrNoReply` (503 `ws.no_reply`) and `ErrDraining` (503 `ws.draining`).
