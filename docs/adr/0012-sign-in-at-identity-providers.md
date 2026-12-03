# 0012: Sign-in at an identity provider ends with a code, not with tokens

Date: 2026-12-03. Status: accepted. Builds on [0002](0002-batteries-as-optional-modules.md), [0005](0005-the-caller-in-the-context.md) and [0010](0010-a-ticket-opens-a-stream.md). Decisions D6 (OIDC in auth v1) and D10 (bearer tokens for every client) set the frame.

## Context

Auth v1 signs people in with a password and at identity providers: any OpenID Connect issuer, Google, Microsoft, and GitHub, which speaks OAuth2 only. Three things can go wrong in such a sign-in, and each has taken accounts over in real systems:

- The sign-in is finished by another browser than the one that started it. Someone starts a sign-in, signs in as themselves and has the victim's browser complete it: the victim is then in the attacker's account, or has linked the attacker's provider account to their own.
- The tokens travel in a URL. A sign-in ends with a redirect to the frontend, and whatever that redirect carries is in the browser's history and may reach logs.
- An account is matched by an email nobody verified. A provider that lets a user type any address, or an account registered with someone else's address, turns "same email" into "same person".

RFC 9700 asks for PKCE and exact redirect URIs. D10 rules out cookie sessions: the API authenticates with bearer tokens, so the end of a sign-in has to hand tokens to JavaScript.

## Decision

**`auth/oidc` is a module of its own, on go-oidc and x/oauth2.** It runs the authorization code flow with PKCE (S256), a state and a nonce, and returns an `Identity`: provider, subject, email, whether the provider verified the email, and name. It keeps no users and no sessions. `Begin` returns the URL to send the browser to and a `Flow`, plain data the application keeps; `Finish` takes the flow and the callback's query. The battery cannot check that the flow belongs to the browser, so its API makes the application hand the flow back and its documentation says where to keep it.

**Building a provider calls nobody.** An issuer's configuration is discovered at the first sign-in and tried again after a failure. An issuer that is down fails the sign-ins made through it with 503 `oidc.provider_unavailable`, and the API still starts: the password sign-in of every user does not depend on Google answering during a deploy. `mail.NewSMTP` and `auth.NewVerifier` behave the same way.

**The flow is kept on the server, under a cookie.** The example app stores the flow in its one-time store (Redis, or memory for one replica) under the hash of a random value, and gives the value to the browser in a cookie: `HttpOnly`, `Secure`, `SameSite=Lax`, for the provider routes only, ten minutes. A callback without the cookie finds no flow. This is not a session cookie, and D10 stands: it authenticates nothing, it only says which browser started this sign-in, and it is gone at the callback.

**The callback ends with a single-use code in the fragment.** The provider's answer is exchanged and verified in the callback, and who signed in is kept for one minute under the hash of a random code. The browser is sent to `FRONTEND_URL/auth/callback#provider=...&code=...`. The frontend trades the code with a POST: `/v1/auth/providers/exchange` for a session, or `/v1/auth/providers/link`, as the signed-in user, to link the provider account. No access or refresh token is ever in a URL, and a failed sign-in lands the same way with `error=<code>`.

**The same code serves sign-in and link, and the POST decides.** The link is allowed by the session that sends the code, not by whoever started the sign-in. A victim tricked into finishing an attacker's sign-in lands with a code in a browser that is not signed in as the attacker, so nothing is linked to the attacker's account.

**An identity is its provider and subject.** The email of an `Identity` is used once, to find an account for a provider account that is linked to none, and only when the provider verified it and the account's own address is verified too. Otherwise the user signs in with the password and links from the account. A provider account with a verified email that no account has creates one, verified and without a password; it gets one through a password reset.

**Microsoft is one tenant, and its email is verified only with `xms_edov`.** The shared endpoints issue tokens whose issuer is the user's tenant, which cannot be checked against a configured one, and Entra lets an administrator set any email on a user.

## Alternatives

- **Verify ID tokens with `auth.Verifier`** (ADR 0011) and write the flow by hand. One dependency fewer. The verifier would need the nonce, the audience rules of ID tokens (`azp`), and discovery; go-oidc has had those reviewed for years, and the module that pays for the dependency is opt-in.
- **Keep the flow in a signed or encrypted cookie**, with no store. It needs a key and a format to maintain, and a flow could be replayed until it expires; the store reads it once.
- **Return the tokens from the callback**, in the fragment. One request fewer. A refresh token would then sit in the browser's history for as long as the tab lives.
- **A cookie session set by the callback.** The usual answer for a browser, ruled out by D10.
- **Discover at startup** and fail fast on a wrong issuer. A wiring mistake would show at the deploy instead of at the first sign-in. It ties every start of the API to a third party, and the mistake is in the log of the first sign-in either way.
- **Link by email whenever the provider says it is verified.** Simpler for the user. An account registered with the victim's address and never verified would be shared, from then on, with whoever registered it.
- **A link route of its own that starts the sign-in** as the signed-in user. The browser navigates to the provider and cannot send the bearer token, so it would need a ticket (ADR 0010), and the link would then follow whoever started the flow, which is the attack described above.

## Consequences

- `auth/oidc` is released on its own, as `auth/oidc/v0.1.0`. The release workflow matches tags of nested modules.
- A sign-in needs the browser to accept a first-party cookie from the API's origin during a top-level navigation. Blocking third-party cookies does not affect it.
- Without Redis the flow and the code live in the process that made them: right for one replica. With several, Redis is required for this feature, as it is for stream tickets.
- An account created at a provider has no password. The routes that ask for the current password answer `account.wrong_password` for it until it sets one through a reset.
- There is no route yet to list or remove the providers linked to an account. Removing one needs the rule that an account keeps a way to sign in.
- `api.Document` lists path parameters and takes `Status`, so the two redirect routes are in the OpenAPI document as what they are.
