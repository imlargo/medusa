# 0013: A hub holds the websockets of its replica, and a backplane finds them

Date: 2026-12-03. Status: accepted. Builds on [0002](0002-batteries-as-optional-modules.md) and [0010](0010-a-ticket-opens-a-stream.md).

## Context

Butter's `api` holds a websocket per phone agent and sends it commands: hang up, transfer, mute. The command comes from an HTTP request or a job, on whichever replica the load balancer or the queue picked. The socket is open on one replica. With more than one replica the two are usually not the same process (#77).

Medusa had no websocket support. Decision D15 chose Redis as what the replicas share, with Postgres `LISTEN/NOTIFY` for deployments without Redis.

## Decision

A battery, `ws`, on `github.com/coder/websocket`.

**A hub per replica.** `ws.Hub` holds the connections opened on its process, each under a key the application chooses: the agent, the device, the call. `Hub.Serve(w, r, key, handle)` upgrades the request and runs `handle`, the application's reading loop, until the connection ends.

**A key has one connection.** Opening another under the same key, on any replica, closes the one before with the status 4000. A command is for an agent, not for a browser tab: "which of the three sockets answers" has no good answer, and one socket per key makes `Request` well defined. An application that wants a socket per tab puts the tab in the key.

**Any replica writes by key.** `Hub.Send(ctx, key, data)` returns once the message is written to the socket. `Hub.Request(ctx, key, id, data)` also waits for the client's reply. Both look in their own connections first and ask the backplane otherwise.

**The wire format is the application's.** The hub moves bytes and never reads them. A reply is paired with its request by an id the application's protocol already carries: the reading loop calls `conn.Resolve(id, reply)` when the client answers, and the `Request` that waits under that id returns, on whichever replica it was made. Butter's agent protocol exists already; a frame format imposed by Medusa would have to wrap it.

**A backplane the hub does not know.** `ws.Backplane` is an interface of six methods with standard types: a registry (`Claim`, `Renew`, `Release`, `Locate`) that says who holds a key, and a channel per replica (`Publish`, `Subscribe`).

**A claim names the connection.** The holder in the registry is the replica and a random id of the connection, opaque to the backplane. A connection that ends releases its own claim and no other, so a client that reconnects to the same replica does not lose its claim to the release of the connection before. A message that tells a replica to close a connection names that holder too: one that arrives late closes nothing. A new connection is claimed before it takes the place of the one before, so a connection that cannot be claimed is refused with 1013 and costs the key nothing. `redis.Backplane` implements it with a key per claim (`SET ... PX ... GET`, renewed three times per minute of lifetime) and pub/sub. It has the same methods and does not import `ws`, so neither battery depends on the other, as with `redis.OneTime` and `auth.TicketStore`. `wstest.Backplane` is the one in memory for tests.

Between two hubs:

```
requester                              holder of the socket
Locate(key) -> replica
Publish(replica, deliver{id, key, data, correlation, timeout})
                                       write to the socket
                                       wait for Resolve(correlation)
                 <- Publish(requester, result{id, data | failure})
```

**At most once.** Pub/sub keeps nothing for a replica that is not listening, and a replica can die after it took a delivery. The requester then gives up at its deadline with `ErrNoReply`; with no claim at all it hears `ErrNotConnected` at once. What must not be lost is a job that sends it again, as everywhere else in Medusa.

**The connection outlives its request.** The context of `handle` keeps the values of the request's context and drops its deadline and cancellation: the app's `middleware.Timeout` puts a deadline on every request, and a socket is not a request.

**Authenticated before the upgrade, with a ticket.** The route that opens the socket checks an `auth.Tickets` ticket of its own purpose and answers a problem document when it refuses. After the upgrade there is no status to refuse with. `ws.WithOrigins` lists the pages that may open a socket, for an application that also trusts cookies.

**A shutdown says so.** `Hub.Drain` closes every connection with the status 1012 (service restart) and refuses new ones with 503. A client that is gone without having said so never answers the close, and the library waits five seconds for it: at the deadline the drain cuts what is left, and that is not a failed shutdown. It runs in a stop hook, before the HTTP server stops, so the client reconnects to a replica that stays. A hijacked connection is not a request the server waits for: without the drain the sockets would be cut with no close frame when the process exits.

**The application ends a connection by its key.** `Hub.Disconnect(ctx, key, code, reason)` closes it on whichever replica holds it, for a caller whose credential was revoked. A hub does not know when a credential ends: the app closes its device socket after one lifetime of an access token, as it does the event stream opened with a ticket (ADR 0010).

**A backplane that is away is said to be away.** `Send`, `Request`, `Connected` and `Disconnect` answer `ws.unavailable`, a 503, and not `ws.not_connected`: the caller can try again.

## Alternatives

- **`gorilla/websocket`.** The most used. It has no context on reads and writes, leaves concurrent writes to the caller, and its close handshake is the application's to write. `coder/websocket` takes a context everywhere, serializes writes, does the handshake in `Close`, and has no dependencies.
- **Broadcast every command to every replica**, with no registry. Simpler, and each replica pays for every message; a key with no connection is only known by a timeout. The registry answers "not connected" at once and gives `Connected` for free.
- **A Redis stream per replica**, so a delivery survives a reconnect of the subscriber. It does not survive the replica dying, which is the case that matters, and it needs trimming and consumer bookkeeping. The caller's deadline covers both cases.
- **Sticky routing at the load balancer.** It sends a client's HTTP requests to the replica of its socket. A job has no load balancer, and neither has a request made on behalf of someone else.
- **A frame format of Medusa's on the wire**, with the id in an envelope. See above: the protocol is the application's.
- **Several connections per key.** See above.
- **The Postgres backplane in the same change.** It needs a dedicated listening connection and a way around the 8000 bytes of a `NOTIFY` payload. Item 10.5 builds that listener for the job queue; the backplane on it followed, behind the same interface ([ADR 0018](0018-a-websocket-backplane-on-postgres.md)).

## Consequences

- An application with one replica uses a hub with no backplane and changes nothing when it adds one later, apart from the option.
- The connections of a replica that died still look open for up to a minute, until their claims expire. A command for one of them ends with `ErrNoReply`.
- When Redis is away, a hub still reaches its own connections. A socket whose key cannot be claimed is closed with 1013 at once, so its client tries again instead of holding a connection nobody else can find.
- A client that reads the status 4000 does not reconnect: it would close the newer connection in turn.
