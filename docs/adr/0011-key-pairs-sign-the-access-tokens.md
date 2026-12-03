# 0011: Key pairs sign the access tokens, and the keys are an ordered list

Date: 2026-12-03. Status: accepted. Builds on [0005](0005-the-caller-in-the-context.md). Decision D11 (#82) chose the algorithm.

## Context

`auth.JWT` signed and verified HS256 with one shared secret. Two things follow from that:

- A service that verifies a token holds the secret that signs it. Butter's engine only needs to know who calls it, and with the secret it could sign a token for anyone.
- The secret cannot change. Tokens carry no key identifier, so a process has one secret, and the deploy that changes it refuses every token signed before.

RFC 8725 and OWASP ASVS 5.0 (V9) ask for algorithms that are pinned, which Medusa did, and for key identifiers.

## Decision

**Tokens are signed with Ed25519 (EdDSA) when the application gives key pairs.** `auth.NewJWTWithKeys(keys)` takes `auth.SigningKey` values, and `auth.NewJWT(secret)` stays as it was. Ed25519 has small keys and signatures, no parameters to choose and no random number at signing time to get wrong. ES256 is added only if a verifier outside Medusa cannot read EdDSA (D11).

**The keys are a list, and the order is the configuration.** The first key signs and every key verifies. Rotation is three deploys that only reorder the list: add the new key last, move it first, remove the old one. There is no "current key" setting to keep in step with the list, and no deploy where one replica signs with a key another has not loaded.

**A secret is one more key in that list.** `auth.SecretKey(secret)` among the keys is how an application leaves HS256: `{secret, key}` still signs HS256 and accepts both, `{key, secret}` signs EdDSA and still accepts HS256, `{key}` ends it. The same three deploys as a rotation. At most one secret: its tokens carry no key ID, so two could not be told apart.

**The key ID is the RFC 7638 thumbprint of the public key.** Nobody names a key, two processes cannot disagree about a name, and a key cannot be published under the ID of another.

**A token is verified with the key its header names, and with nothing else.** The algorithm picks the kind of key (the secret for HS256, a public key for EdDSA) and the ID picks which. The parser only accepts the algorithms of the keys it holds. So `none`, an algorithm of no key, an HS256 token "signed" with a public key and an unknown ID are all refused.

**Public keys are published as a JWKS** by `JWT.JWKS()`, and **`auth.Verifier` verifies with a JWKS it fetches**: another service's, or an identity provider's. It holds no key that signs. It needs the issuer, accepts EdDSA unless told ES256 or RS256, keeps the set for an hour, and fetches again when a token names a key it does not have, at most once a minute, because anyone can send such a token. Until it holds a first set it answers `ErrKeySetUnavailable`, a 503, and not `auth.invalid_token`: a client told its token is invalid signs the user out. The fetch belongs to no request: a caller that goes away does not cancel it, and a set with no keys does not replace the one held.

## Alternatives

- **ES256.** Read by every JWT library, including old ones. It needs a random number per signature, and a bad one leaks the key. Kept as the fallback of D11.
- **RS256 for signing.** The default of most identity providers, with keys and signatures ten times larger. The verifier reads it, because that is what the providers publish; Medusa does not sign with it.
- **A key ID chosen by the application** (`kid: "2026-12"`). Readable, and one more value to configure, to keep unique and to keep the same on every replica.
- **A separate option for the old secret** (`WithLegacySecret`). It expresses the last two steps of the move and not the first one, where the secret still signs and the key is only accepted.
- **A `Verifier` on the core's `httpclient`.** It would raise the core version `auth` requires for one call. The verifier takes an `auth.HTTPClient`, which `*http.Client` and `*httpclient.Client` both are.
- **A public key as a `SigningKey`**, so that a service could verify EdDSA and HS256 with one `JWT` and no fetch. It would make "the first key signs" false for some lists. A service that has to accept both for a while tries a `Verifier` and then the secret, in an `AuthenticatorFunc`.

## Consequences

- An application that calls `NewJWT` changes nothing. The changelog of `auth` says how to move to key pairs.
- The private keys are configuration, as PEM. The application reads them from its secret store; Medusa does not generate or store keys.
- A verifier trusts a removed key for as long as it keeps the set: up to an hour, and longer while the issuer cannot be reached. Revoking one token is still the job of a short expiry and of refresh tokens (ADR 0005).
- The example app derives its rate limiter's cluster key from the keys every replica shares. With key pairs alone that value changes at each step of a rotation, so for the length of a deploy old and new replicas count separately.
- Whether OIDC sign-in (8.8) verifies ID tokens with this `Verifier` or with go-oidc is decided there. It would need the nonce and claims such as `email`, which can be added without a break.
