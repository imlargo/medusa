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
- **An `Authenticator`.** `Tickets.Authenticate` reads `?ticket=`, so a Gin route for a websocket takes `auth.Middleware(tickets)`.

The ticket is still in the URL, and still ends up in the logs. By then it has been used, or it expires in seconds.

The store is an interface of two methods with standard types, `TicketStore`: `Put` and `Take`. `auth.NewMemoryTicketStore` serves one process. `redis.OneTime` serves several replicas with `SET` and `GETDEL`; it has the same two methods and does not import `auth`, so neither battery depends on the other (ADR 0002). The app picks the Redis one when `REDIS_URL` is set.

A stream opened with a ticket has no token whose expiry could end it. The app ends it one access-token lifetime after it opened.

## Alternatives

- **The access token in the URL**, as before. It is what this decision removes.
- **A session cookie.** The browser sends it with `EventSource` and `WebSocket` by itself. It needs the API and the page on the same site, `SameSite` and CSRF handling for the routes that write, and a second way to authenticate next to bearer tokens. D10 chose bearer tokens for every client. An app that already has cookie sessions does not need tickets.
- **`fetch` with a streamed body instead of `EventSource`.** It can send the header. It gives up the browser's reconnection and `Last-Event-ID`, which each client then writes itself, and it does nothing for `WebSocket`, which has no such alternative.
- **The token in the `Sec-WebSocket-Protocol` header.** It works for websockets only, and it puts a credential in a header that proxies log as a protocol name.
- **A short-lived JWT as the ticket.** No store, but then it is not single use: whoever reads it within its lifetime opens a stream too. Single use needs a store, and with a store the JWT adds nothing.

## Consequences

- A browser cannot let `EventSource` reconnect by itself: the URL carries a spent ticket and the reconnection answers 401. The client asks for a new ticket and opens a new `EventSource`. A new one sends no `Last-Event-ID`, so the app's stream also reads the cursor from `?last_event_id=`.
- Opening a stream costs a request more.
- With several replicas and no Redis, a ticket issued by one replica is unknown to the others, as with the app's rate limits and its event log: one replica without Redis, or Redis.
- When the ticket store is down, no browser can open a stream. Clients that send the header are not affected.
- `access_token` in the URL of the example app's stream is no longer read. The app has no clients (context.md); an application copied from it that relies on the parameter moves its browser clients to tickets in the same release.
