# 0020: A request names its organization

Date: 2026-12-03. Status: accepted. Builds on [0005](0005-the-caller-as-a-principal-in-the-context.md) and [0007](0007-each-feature-owns-its-tables.md). What a role allows became permissions, apart from the scopes of the credential, in [0022](0022-what-a-role-allows-is-a-permission.md).

## Context

`auth.Principal` has a `Tenant`, and nothing in the app filled it. Butter is a workspace product: a user belongs to several workspaces with a role in each, and every read and write of customer data happens in one of them. Roadmap 9.1 asks for organizations, memberships and roles, for the tenant of the principal to come from the membership, and for a user to switch between organizations. D12 decided that tenant data is filtered in the app, with Row Level Security behind it.

The open question was where a request's organization comes from. Three places can hold it: the server (a column of the session or of the user), the access token (a claim), or the request.

## Decision

- **The path names the organization.** A route that acts in one is `/v1/organizations/{organization_id}/...`, registered on the group `g.tenant`. There is no "active organization" on the server: a client switches by calling the routes of another one, and `GET /v1/organizations` lists what it can switch to, with the role in each.
- **The membership is read on every request,** by `org.Handler.Enter` under `auth.Enrich`: one lookup by primary key. The principal leaves it with the organization as `Tenant` and the scopes of the caller's role. A member who was removed, or whose role changed, is treated as such at the next request, not when the token expires.
- **Not a member and no such organization answer the same:** 404 `org.not_found`. The ID of an organization says nothing to someone outside it.
- **Handlers read the organization that `Enter` checked,** never from their input (`org.Entered`). `Enter` marks the request it let in, and `Entered` reads that mark, not `Principal.Tenant`, which a token or a job can also fill. A route that takes an `organization_id` and was registered outside `g.tenant` fails with a 500 at its first call, where reading the input would have served any organization to anyone signed in.
- **Three roles, in the app:** `owner`, `admin`, `member`, as text in `memberships.role` and a Go type in `org`. What a role may do on the organization is a set of scopes (`org.Role.Scopes`), checked at the route with `api.Scopes(auth.Require, ...)`. They come from the membership alone: `Enter` drops one that the token carried.
- **Two rules need the stored roles, and are the service's.** Nobody gives or takes away a role above their own, so only an owner makes or changes an owner (`org.role_not_allowed`). An organization always has an owner (`org.last_owner`). Both read the roles in the transaction of the change, after a `SELECT ... FOR NO KEY UPDATE` of the organization's row, which does not hold up the inserts of rows that reference it: two owners who step down at once take turns, and the second is refused.
- **Members are added through the Go API** (`org.Repository.AddMember`) until invitations (9.2) are the route for it. No route adds a user by ID: it would let an admin put anyone in an organization without their consent.

## Alternatives considered

- **The active organization on the session or the user** (Better Auth, Laravel Jetstream). The request carries no organization and the server remembers the last one chosen. Two tabs of one browser share the session: after a switch in one, the other shows organization A and writes to B. It also makes every tenant route depend on a write that happened earlier.
- **The organization as a claim of the access token.** No lookup per request. A switch is then a new token, and a removed member keeps access until the token expires, unless the membership is read anyway.
- **A header** (`X-Organization-ID`). The same statelessness. A request that forgets it needs a rule (refuse, or a default organization), a URL no longer says what it returns, and logs and caches that key on the URL mix tenants.
- **Roles as rows of a table.** Custom roles per organization. Nothing asks for them yet, and a role the code does not know cannot be given a rule. Roadmap 9.4 maps roles to permissions in the app.
- **A membership cache.** It saves the lookup and delays a removal by its lifetime. The lookup is one row by primary key, on a connection the request takes anyway.

## Consequences

- Every tenant route costs one more query. A route that reads the membership again for a rule (the changes of members) reads it inside its transaction.
- The membership is checked before the idempotency store, so a stored answer is replayed only to a member. A client that repeats a leave or a delete with the same `Idempotency-Key` gets 404 `org.not_found`, not its first 204: it treats both as done.
- Every member reads the list of members, with their email addresses.
- A token is not bound to an organization: an access token that leaks reaches every organization of its user, as the user does.
- A feature with tenant data hangs its routes under `/organizations/{organization_id}/` and takes the organization from `org.Entered`. The check that fails CI on a query that forgets the tenant is roadmap 9.3.
- Deleting an organization deletes its memberships by cascade. A feature with tenant data references `organizations (id)` with `ON DELETE CASCADE`, or reacts to an event the `org` feature will then publish: there is none yet, since nothing listens.
- A user who is deleted leaves their organizations by cascade, which can leave one without an owner. Nothing deletes users yet: erasure (9.8) decides what happens to an organization whose only owner goes.
