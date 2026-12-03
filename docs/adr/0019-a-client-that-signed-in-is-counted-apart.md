# 0019: A client that signed in is counted apart

Date: 2026-12-03. Status: accepted.

## Context

The app slows the sign-ins of an account after five failed in a row, up to one attempt every fifteen minutes (`throttle`, roadmap 8.7). The count is per account, because guesses come from many addresses.

That makes the count a way to keep the owner out. Someone who sends one sign-in a second for an email takes every attempt the wait allows. The owner's right password is then answered like a wrong one, and the five free attempts a password reset gives back are used up within seconds. OWASP ASVS 5.0 6.1.1 asks for a defense against this, and the app had none (#158).

## Decision

**A client that signed in to an account gets a device token, and its sign-ins are counted with that token alone.** This is OWASP's device cookie. `throttle.Attempt(ctx, email, device)` looks the token up for that account. A known one puts the attempt in a count of its own, with the same free attempts and the same waits; anything else counts with the strangers. The guesses of a stranger fill the strangers' count and never the owner's.

**The token travels in the body, not in a cookie.** The API signs in with JSON and answers with tokens the client stores; it sets no cookie outside the provider sign-in. `Session.DeviceToken` comes back from registration and login, and `device_token` is an optional field of the login. Both are additive.

**The token is opaque and its hash is in a table.** 256 random bits, kept as a SHA-256 in `login_devices` with the hash of the account's email and an expiry: 90 days after the last sign-in that presented it. A lookup is one read by primary key. An account keeps its ten newest, since each token is a count someone who steals it can use.

**It is not a credential.** A sign-in with the token and a wrong password fails, and is counted. The token of another account counts as none, so an attacker's own account buys nothing.

**A reset forgets the clients, and its link's token becomes the next one.** Whoever knew the old password may hold a device token, so `throttle.Recovered` deletes them with the password. The owner still has to get in while the guesses go on, so the token of the reset link, which only the owner's client has, is stored as that client's device token: the page signs in with the new password and sends it as `device_token`.

**A known client's success gives the strangers nothing back.** `Succeeded` forgets only the count the sign-in was in. Before, every sign-in of the owner gave whoever was guessing five free attempts again.

**The guesses at the current password of a signed-in caller stay with the strangers.** `reauthenticate` (a change of password or of address) presents no device: its caller is in already, so no one is kept out by that wait.

## Alternatives considered

- **Sign the owner in at the end of a reset.** The reset would answer with a session, and nothing more would be needed after it. It changes the status and the body of `POST /v1/auth/password/reset`, a breaking change of the contract, to cover one of the two cases; the client that signed in before would still need the token.
- **A signed token, with no table.** No write per new client. It cannot be forgotten at a reset without a version on the account, and the app signs with keys that also sign access tokens: one more thing that must never be accepted as the other.
- **A cookie.** What OWASP describes, and nothing for the client to store. The API would set a cookie on a JSON route for the first time, with the `SameSite` and CORS credentials rules that brings, and a native client would handle one for this alone.
- **A CAPTCHA after failures.** It stops scripts and asks every owner to solve one while the account is attacked. It needs a provider, and it is the rate limiter's place.
- **Lock by client address.** The limiter already counts by address. The attack this count exists for comes from many.

## Consequences

- A frontend keeps `device_token` per account, where it keeps what outlives a session (not with the tokens it deletes at sign-out), and sends it at the next sign-in. One that does not is treated as before.
- A stolen device token is about 100 more guesses a day at one account until it expires or the password is reset.
- A change of address leaves the known clients under the old one: they are strangers once, and known again after that sign-in.
- The daily purge deletes the tokens that expired.
- `account_sign_ins_total` says how sign-ins end, by result and by whether the client was known, with no address.
