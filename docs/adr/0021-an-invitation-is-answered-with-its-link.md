# 0021: An invitation is answered with the link mailed to its address

Date: 2026-12-03. Status: accepted. Builds on [0020](0020-a-request-names-its-organization.md) and [0012](0012-sign-in-at-identity-providers.md).

## Context

An organization (ADR 0020) had one member, its creator, and no route added another: adding a user by ID would put people in organizations without their consent. Roadmap 9.2 asks for invitations by email with a role, a token stored hashed with an expiry and mailed from a job, accept and decline, a list and a revoke for admins, and an event when one is accepted.

The address invited may have no account. The app's one-time tokens (`one_time_tokens`, the `token` feature) belong to a user, so they cannot name an invitation.

## Decision

- **An invitation is a row of `invitations`,** owned by the `org` feature: the organization, the address, the role, who invited and an expiry of seven days. An address has one per organization. Inviting it again replaces the role and the expiry and voids the link mailed before.
- **The row exists only while it waits.** Accepting, declining and revoking delete it, and a nightly job deletes the ones that expired. What happened to an invitation is the audit log's to keep (roadmap 9.6), not this table's.
- **The link carries an `auth.OneTimeTokens` token whose store is the invitation's own row** (`token_hash`, `token_expires_at`). The subject of a token is the ID of its invitation. The job that mails the invitation issues the token, so no request ever holds it, and a job that runs twice mails a new link and voids the first.
- **Accepting needs a session, and the account that verified the invited address** (`POST /v1/invitations/accept`, on `g.protected`). The token proves the mailbox and the session proves the account, as the rule on mailed links in `AGENTS.md` asks of a verification link. An account with another address gets 403 `org.invitation_for_another_address`, and one that has that address and has not verified it gets 403 `org.address_not_verified`: registering an address proves nothing, so without this whoever got the link forwarded would register the address, when it has no account yet, and join. The link keeps working after both, since the token is redeemed in the transaction of the answer. Someone invited before they had an account registers with that address, follows the verification link, then accepts: two mails, which is the price of not trusting a forwarded one.
- **Declining needs only the link** (`POST /v1/invitations/decline`, public): whoever received the mail may say no without creating an account.
- **Nobody invites above their own role.** The rule is the one for changing a member (`Role.mayChange`), read under the lock of the organization: an admin invites members and admins, an owner anyone.
- **An organization has at most 100 invitations waiting** (`org.too_many_invitations`). Each one is a mail to an address that did not ask for it, sent in the name of the deployment. Inviting an address again takes no new place.
- **Deleting an organization deletes its invitations first,** in the same transaction and before the row of the organization. An accept holds its invitation and then references the organization from the new membership; a delete that held the organization and reached the invitation by the cascade would wait on it the other way round.
- **`org.invitation_accepted` is published in the transaction that creates the membership.** Nothing subscribes yet. A user who is already a member when they accept keeps their role, and no event is published.
- **The concurrency key of the mail jobs moved to `mails.Concurrency`,** from `account`: `org` sends mail too, and a feature does not import another one for a constant.

## Alternatives considered

- **A table of tokens of its own, or `one_time_tokens` without the reference to a user.** One more table to purge, or a migration that loosens a constraint of another feature. An invitation has one link at a time: a column holds it.
- **Accept with the link alone, for any signed-in account.** A forwarded mail would then put someone else in the organization, with the role chosen for the person invited.
- **Accept without a link, for an account whose verified address was invited.** No token to store. A new user would verify their address with one mail and accept with another, and the criterion of a mailed token would be unmet.
- **Registration that takes the token and joins in one request.** One call instead of two. `account` would then call `org`, against the direction features depend in, or the token would travel in an event.
- **A route that shows the invitation of a token** before it is answered. `auth.OneTimeTokens` redeems and has no read that leaves the token: the mail says which organization and which role.
- **Keeping answered invitations** with a status. A history. The list of what waits would then filter every read, and the table would grow with every answer.

## Consequences

- Accepting does not verify the address of the account, though the token proves the mailbox: `account` owns that rule and its cache of users. A new user who joins by invitation still verifies their address for the routes that ask for it.
- An invitation outlives the role of whoever sent it: an admin who was demoted or removed leaves valid invitations behind, which an admin revokes.
- The frontend page of the link (`FRONTEND_URL/invitation#token=...`) cannot show the organization before the answer. It offers accept and decline, and sends the user to sign in or register first for the former.
- A deployment's mail volume now depends on its users, not only on sign-ups: the rate limit of the API is what bounds it. The limit per organization bounds what waits, not what is sent: inviting one address again, or inviting and revoking, sends a mail each time. A quota of invitation mails per account is #190.
- Whoever may invite may revoke or replace any invitation of the organization, also one an owner sent for the owner role: an admin lowers nobody's standing by it, since an invitation is not yet a member.
