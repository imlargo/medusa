# 0014: The queue admin is a handler behind a token, with a page that holds no data

Date: 2026-12-03. Status: accepted. Builds on [0004](0004-job-queue-on-postgres.md).

## Context

`queue.Client` could list failed jobs, retry one and cancel by key, and nothing exposed it. Operating the queue meant a SQL session on production: to see why a render failed, to put it back, to stop one that was enqueued by mistake. Butter's worker runs renders that take minutes and bill a customer, so this is routine, not an incident.

The worker already serves `/metrics` and `/health` on a port of its own, which deployments keep off the public network.

## Decision

A package of the `postgres` battery, `queue/queueadmin`, whose `New(jobs, logger, token)` returns an `http.Handler`. The application mounts it where it wants; the example app mounts it on the worker's port at `/queue/`, only when `QUEUE_ADMIN_TOKEN` is set.

- **JSON routes do everything.** `GET /queues`, `GET /failed`, `GET /jobs`, `POST /jobs/{id}/retry`, `POST /jobs/{id}/cancel`. A script or `curl` is a first-class client.
- **One credential, a bearer token.** Compared in constant time, at least 32 bytes or `New` panics. It is separate from every other secret of the application: it is not the JWT key, and an API user's token is not accepted.
- **The page is static.** `GET /` serves HTML, a script and a stylesheet embedded in the binary. It holds no data and needs no token: it asks the operator for the token, keeps it in `sessionStorage`, and calls the JSON routes with it. Its Content-Security-Policy allows nothing from another origin and no inline script.
- **Payloads are shown unless the application says no.** `WithoutPayloads()` is for queues whose payloads hold personal data. The example app uses it. Errors are always shown, as the handlers returned them: an error that quotes personal data is already wrong for the log.
- **An error has a code.** `{"code": "not_found", "error": "..."}`, with four codes. The `postgres` battery does not require the core, so it is not the core's problem document.
- **Every change is logged,** with the job and the address the request came from, which behind a proxy or a port-forward is the proxy's. A request without the token is logged too.
- **The client grew what the handler needed:** `KindStats`, `Active` and `CancelJob`. The handler uses only the exported API of `queue.Client`, so an application can build another view on the same calls.

## Alternatives

- **A cookie session with a login form.** It needs CSRF protection for the two POST routes, a session store or a signed cookie, and a logout. A header the browser does not send by itself cannot be forged from another site, so the token as a bearer needs none of it.
- **HTTP Basic.** The browser asks for the password by itself, with no script. But it then sends the credential on every request to the origin, including one another site makes the browser send, so the POST routes would need CSRF protection after all, and there is no way to sign out.
- **The application's own auth, with a scope.** Right for a product that has operators as users. It would tie the handler to the `auth` battery and to the API's port, and a worker has neither. An application that wants it puts its own middleware in front of the JSON routes and sets the header for them; the page, which asks for the token itself, is then replaced by the application's own.
- **Server-rendered HTML.** Two renderings of the same data to keep in step, and the HTML routes would carry the credential problem above. The page as a client of the JSON routes is one contract.
- **A separate module with a full UI,** as River UI or Horizon are. More than the need: a list, two buttons and the depth. The JSON routes leave the door open.
- **Routes on the API's port, under `/admin`.** The public network would then reach a route that retries any job, with one shared token as its only guard.

## Consequences

- An operator sees the queue and acts on it with a browser or `curl`, through a port-forward or a private network.
- The token is all-powerful over the queue and shared by whoever operates it: the log says an action happened and from where, not who did it. An application that needs names puts its own auth in front.
- The token lives in the tab's `sessionStorage`, readable by any script of that origin. The origin serves nothing else that runs scripts, and the policy refuses injected ones; everything the page shows is set as text.
- `/queues` counts the table on each call, and the two lists read it by ID with no index of their own, which on a table with millions of finished jobs and few failed ones walks most of it. That is fine for a person and wrong for a loop: dashboards read `/metrics`. An index over the unfinished jobs is the fix if it comes to matter; building one on a live table is not something `Install` does unasked.
- Listing is by ID, newest first, with a cursor. There is no search by payload.
