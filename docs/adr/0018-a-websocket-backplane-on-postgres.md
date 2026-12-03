# 0018: A websocket backplane on Postgres

Date: 2026-12-03. Status: accepted. Builds on [0013](0013-a-hub-holds-the-websockets-of-its-replica.md) and [0017](0017-an-enqueue-notifies-and-the-poll-stays.md).

## Context

A `ws.Hub` reaches a socket on another replica through a `ws.Backplane`: a registry of who holds each key, and a channel to each replica. The only one for several replicas was the `redis` battery's. Decision D15 chose Redis, with Postgres `LISTEN/NOTIFY` for a deployment without it, and ADR 0013 left that mode for when the `postgres` battery had a listener. ADR 0017 built it.

The interface was written with Redis in mind. Postgres differs in four ways:

- Nothing expires by itself.
- `SET key value GET` has no one-statement equal that returns the value it replaced, before the `RETURNING old` of Postgres 18.
- A notification carries text, at most 7999 bytes, and the name of a channel has at most 63.
- A commit that notifies takes a lock of the whole server until it is on disk (ADR 0017).

## Decision

- **`postgres/backplane`, a package of the `postgres` battery,** with the six methods of `ws.Backplane` and no import of `ws`. `Install` creates its tables, next to the queue's and the idempotency store's.
- **A claim is a row with an expiry** in `medusa_ws_claims`. A row past its time is nobody's in every statement that reads it, and any subscribed replica deletes such rows once a minute. Time is the database's, so the clocks of the replicas do not matter.
- **`Claim` is one `INSERT ... ON CONFLICT DO UPDATE`** that writes the holder it replaces into a column of the row, `previous`, and returns it. Of two claims at the same moment the second waits for the row of the first and reads its holder: no connection is displaced without its hub hearing of it.
- **Both tables are `UNLOGGED`.** A claim is rewritten at every renewal and a stored message lives for milliseconds. Neither is worth the write-ahead log, and a hub already takes a key nobody holds when it renews. After a crash of the server, or on a standby that was promoted, the tables are empty and fill again within one renewal.
- **A replica's channel is a hash** of the backplane's name and the replica's, since both are the caller's and a channel has 63 bytes.
- **A message travels in the notification, in base64, when it fits** (5997 bytes). A longer one is a row in `medusa_ws_messages`, written in the statement that notifies its id; the replica deletes the row as it reads it. One nobody read is purged after five minutes.
- **Each subscription is a `postgres.Listener`:** one connection beside the pool per hub, opened again when it drops. `WithConnect` gives it another way to the database through PgBouncer in transaction mode.
- **The backplane has a name,** as the Redis one has a prefix: two hubs of one database with keys of their own do not meet.
- **Neither table has an index on its expiry.** The purge reads hundreds of rows once a minute, and an index on a column that every renewal changes would turn each renewal into a write to it.
- **`Renew` and the first subscription are bounded by the backplane,** ten and thirty seconds: the hub calls both with a context that has no deadline, and pgx has no timeout of its own. A replica that cannot listen fails to start, as with Redis.
- **The app uses it when `SOCKET_BACKPLANE=postgres`,** and never by default. `migrate` installs its tables either way.

## Alternatives considered

- **One channel for every replica,** the replica in the payload. No hash. Every message would wake every replica.
- **Advisory locks as claims.** They free themselves when the session dies, which is the expiry. They belong to a session, so each replica would hold its claims on its listening connection, and `Locate` would read `pg_locks`. A pooler ends it.
- **Every message as a row, the notification only a hint.** One path. It makes the usual message, a few hundred bytes, two writes and a delete.
- **Logged tables.** They survive a failover. What they would keep is claims that a hub restores at its next renewal, at the price of a log record per socket per renewal.

## Consequences

- A deployment with several replicas and no Redis reaches its sockets from any of them.
- The cost is the database's: a write per open socket at each renewal, a notifying commit per message between replicas, and those commits go one at a time on the whole server, with the queue's enqueues. Hundreds of sockets and tens of messages a second are what it is for. Past that, Redis.
- After a failover of the database a socket is not found for up to one renewal, and a command to it answers `ws.not_connected`. A replica also has to notice that its listening connection is gone, which takes up to 35 seconds when nothing closed it: commands to its sockets end with `ws.no_reply` meanwhile.
- A socket now depends on the database after its ticket: one that cannot be claimed is closed, where a hub without a backplane held it regardless. This is why the app does not choose it by default for one replica.
- It is not all a deployment without Redis needs for several replicas: the app's tickets for sockets and streams are per process without Redis, so the ticket and the connection have to reach the same replica, unless they are kept in Postgres too (`postgres/onetime`, `TICKET_STORE=postgres`, #178). The event stream stays per process.
- A message is still written at most once: one published while its replica reconnects is lost, and the requester gives up at its deadline.
- Through PgBouncer in transaction mode a replica hears nothing unless `WithConnect` dials the database: every command to a socket on another replica would end with `ws.no_reply`.
