# 0010: A single-use ticket opens a stream, never a token in the URL

Date: 2026-12-03. Status: accepted. Builds on [0005](0005-the-caller-in-the-context.md).

## Context

A browser opens a server-sent events stream with `EventSource` and a websocket with `WebSocket`. Neither can set the `Authorization` header. The example app worked around it by accepting the access token as an `access_token` query parameter.

A URL is not a place for a credential. It is written to the access log of every proxy on the way, kept in the browser's history and sent to other sites in `Referer`. An access token read there works until it expires, for minutes. OWASP ASVS 5.0 asks that tokens never travel in URLs. The same problem comes back with websockets reachable from any replica (#77).

## Decision

The client trades its access token for a ticket, and the ticket for one connection:

```
POST /v1/events/ticket        Authorization: Bearer <access token>   ->  {"ticket": "...", "expires_at": "..."}
GET  /v1/events?ticket=...                                           ->  the stream
```

`auth.Tickets` issues and redeems them:

- **Single use.** `Redeem` takes the ticket out of the store in one atomic step. Of two connections that present it, one gets in.
- **Short.** It works for 30 seconds (`DefaultTicketTTL`), the time to open the connection it was asked for.
- **Opaque and hashed.** It is 130 random bits. The store keeps its SHA-256, so a dump of the store opens nothing.
- **Bound to the principal.** The store keeps who it was issued to (kind, subject, tenant, scopes). The connection runs as that principal, with `MethodTicket` as its method.
- **Bound to a purpose.** A `Tickets` is built for one kind of connection (`"events.stream"`), and the purpose is hashed into the key the ticket is stored under. A ticket asked for the event stream does not open a websocket built on another `Tickets`, also when both share a store.
- **Not renewable.** `Issue` refuses a principal that authenticated with a ticket. Otherwise a ticket would buy the next one and a session would go on with no credential ever shown again.
- **An `Authenticator`.** `Tickets.Authenticate` reads `?ticket=`, so the Gin route that opens a websocket takes `auth.Middleware(tickets)`. It is for that route only: on ordinary routes a ticket read from a log before it expired would be a full credential.

The ticket is still in the URL, and still ends up in the logs. By then it has been used, or it expires in seconds.

The store is an interface of two methods with standard types, `TicketStore`: `Put` and `Take`. `auth.NewMemoryTicketStore` serves one process. `redis.OneTime` serves several replicas with `SET` and `GETDEL`; it has the same two methods and does not import `auth`, so neither battery depends on the other (ADR 0002). The app picks the Redis one when `REDIS_URL` is set.

A stream opened with a ticket has no token whose expiry could end it: a `Principal` carries no expiry, so the ticket does not either. The app ends such a stream one access-token lifetime after it opened. A token with a second left therefore buys a stream that lasts a whole lifetime more. Access tokens are stateless and cannot be revoked in this app, so the bound moves from one lifetime to two; an application that revokes sessions ends its streams from there.

A ticket was not bound to the client's address or origin. An address changes under a mobile client between the two requests, and the origin adds nothing: the route that issues the ticket already needs the bearer token.

## Alternatives

- **The access token in the URL**, as before. It is what this decision removes.
- **A session cookie.** The browser sends it with `EventSource` and `WebSocket` by itself. It needs the API and the page on the same site, `SameSite` and CSRF handling for the routes that write, and a second way to authenticate next to bearer tokens. D10 chose bearer tokens for every client. An app that already has cookie sessions does not need tickets.
- **`fetch` with a streamed body instead of `EventSource`.** It can send the header, and a client that reads the stream that way needs no ticket: the app's stream still takes the header. It does nothing for `WebSocket`, which has no such alternative, so it cannot be the only answer.
- **The token in the `Sec-WebSocket-Protocol` header.** It works for websockets only, and it puts a credential in a header meant for a protocol name.
- **A short-lived JWT as the ticket.** No store, but then it is not single use: whoever reads it within its lifetime opens a stream too. Single use needs a store, and with a store the JWT adds nothing.

## Consequences

- A browser cannot let `EventSource` reconnect by itself: the URL carries a spent ticket and the reconnection answers 401. The client asks for a new ticket and opens a new `EventSource`. A new one sends no `Last-Event-ID`, so the app's stream also reads the cursor from `?last_event_id=`.
- Opening a stream costs a request more.
- The route that issues a ticket refuses an `Idempotency-Key` (400 `events.ticket_with_idempotency_key`). The protected group stores the answer of a request sent with one, which would keep the ticket in the clear in the idempotency table and hand a client that repeats its key a ticket that is already used.
- Only users get a ticket for the event stream (403 `events.users_only`): the stream's topics are a user's.
- With several replicas and no Redis, a ticket issued by one replica is unknown to the others, as with the app's rate limits and its event log: one replica without Redis, or Redis. Since #178 the `postgres` battery has a third store, `onetime.New(pool, prefix)`, which the app uses with `TICKET_STORE=postgres`: the tickets cross replicas, the event log still does not.
- When the ticket store is down, no browser can open a stream. Clients that send the header are not affected.
- `access_token` in the URL of the example app's stream is no longer read. The app has no clients (context.md); an application copied from it that relies on the parameter moves its browser clients to tickets in the same release.
