# 0022: What a role allows is a permission, apart from the scopes of the credential

Date: 2026-12-03. Status: accepted. Changes one point of [0020](0020-a-request-names-its-organization.md).

## Context

ADR 0020 put what a member's role allows into `Principal.Scopes`, next to the scopes a token or an API key carries, and checked both with `auth.Require`. One list then answered two questions:

- What was this credential issued for? An API key limited to `orders:read`, a token of a partner's integration.
- What may this caller do in this organization? An owner deletes it, a member does not.

A request needs a yes to both, and one list gives an "or". `org.Handler.Enter` had to drop from the token's scopes every name a role could grant, and each new role permission had to be added to that list (`roleScopes`) or a token that carried the name would have it in every organization. A route could not ask for both, so the first API key limited to a scope would have gained whatever its owner's role allows. Roadmap 9.4 asks for `auth.Can` over a map from roles to permissions that the app defines.

## Decision

- **`Principal.Permissions`** is what the principal may do in its tenant because of what it is there. The application fills it per request in its `auth.Enrich`, from the role it reads then. A credential never carries it, and `Principal.Metadata` leaves it out, as it does scopes: a job decides again.
- **`auth.RequirePermission(permissions...)`** guards a route and answers 403 `auth.permission_denied`. **`auth.Can(ctx, permission)`** and `Principal.Can` ask inside a handler or a service.
- **`api.Permissions(guard, permissions...)`** is the route option. The document lists them on the route as `x-permissions`: OpenAPI's `security` names scopes of a scheme, and a permission is not one.
- **Scopes are not changed.** `auth.Require` and `api.Scopes` check what the credential allows. A route may ask for both.
- **The map from roles to permissions is the application's,** as plain Go: `permissions` in `org/org.go`, read through `org.Role.Permissions`. The battery holds the list of one request, never the roles: it does not know what a role is, and an application with roles per project or plans per tenant fills the same field.
- **A rule about one resource** (only its author edits it) stays in the service, with its declared error. Permissions are names, not predicates.

## Alternatives

- **Keep role permissions in `Scopes`** (ADR 0020 as written). No new API. Rejected for the "or" above: it is safe only while every credential has every scope, and the stripping list is a thing to forget.
- **`auth.Roles`: the battery holds the map**, `Principal.Role` names the role, `Can` looks it up. Rejected: the battery would need the map at every call or as a global, a principal with two sources of permissions (a role and a plan) would not fit, and the application gains nothing over one line in its `Enrich`.
- **A policy engine** (Casbin, OpenFGA, Cerbos). For relations between resources or policies edited at runtime. It stays a recipe (roadmap 1.5): its check goes in an `Enrich` or in the service.

## Consequences

- The organization routes answer 403 `auth.permission_denied` where they answered `auth.insufficient_scope`, and no longer list a scope in `security`. They were merged the same day and are in no release of a client.
- `auth` and `api` gain names and lose none. An application that put role permissions in `Scopes` keeps working, and moves when it issues its first limited credential.
- A route that asks only for a permission is open to every credential of the member. The app issues no limited credential today. The first one (an API key with scopes) needs `api.Scopes` on every route of `g.tenant` it must not reach.
- A permission added to a role holds at the member's next request. Nothing is cached and no token is reissued.
