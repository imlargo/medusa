-- name: UpsertInvitation :one
-- An address has one invitation per organization: inviting it again
-- starts it over, with the new role, inviter and expiry, and the link
-- mailed before stops working.
INSERT INTO invitations (organization_id, email, role, invited_by, expires_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (organization_id, email) DO UPDATE
SET role = EXCLUDED.role, invited_by = EXCLUDED.invited_by, expires_at = EXCLUDED.expires_at,
    token_hash = NULL, token_expires_at = NULL, created_at = now()
RETURNING id, organization_id, email, role, invited_by, expires_at, created_at;

-- name: GetInvitation :one
-- cross-tenant: found by its own ID, which comes from the token of its
-- link or from the job that mails it, never from a request.
SELECT id, organization_id, email, role, invited_by, expires_at, created_at
FROM invitations
WHERE id = $1;

-- name: ListInvitations :many
SELECT id, organization_id, email, role, invited_by, expires_at, created_at
FROM invitations
WHERE organization_id = sqlc.arg(organization_id) AND id > sqlc.arg(after) AND expires_at > now()
ORDER BY id
LIMIT sqlc.arg(page_size)::bigint;

-- name: CountOtherInvitations :one
-- The invitations that wait for other addresses: inviting an address again
-- adds none.
SELECT count(*)
FROM invitations
WHERE organization_id = $1 AND email <> $2 AND expires_at > now();

-- name: DeleteInvitationsOfOrganization :exec
DELETE FROM invitations
WHERE organization_id = $1;

-- name: RevokeInvitation :execrows
DELETE FROM invitations
WHERE organization_id = $1 AND id = $2;

-- name: DeleteInvitation :execrows
-- cross-tenant: the invitation its own link answered, by the ID the token
-- gave.
DELETE FROM invitations
WHERE id = $1;

-- name: DeleteExpiredInvitations :execrows
-- cross-tenant: the purge of what expired, in every organization.
DELETE FROM invitations
WHERE expires_at < now();

-- name: SetInvitationToken :execrows
-- cross-tenant: the invitation a link is mailed for, by ID.
UPDATE invitations
SET token_hash = $2, token_expires_at = $3
WHERE id = $1;

-- name: TakeInvitationToken :one
-- cross-tenant: the token is the credential, and names its invitation.
-- Clearing the hash is what makes the link single use: of two requests with
-- the same token one finds the row and the other finds none. In the
-- transaction of the answer, so a request that is refused leaves the link
-- working.
WITH taken AS (
    SELECT held.id, held.token_expires_at
    FROM invitations held
    WHERE held.token_hash = $1
    FOR UPDATE
)
UPDATE invitations
SET token_hash = NULL, token_expires_at = NULL
FROM taken
WHERE invitations.id = taken.id
RETURNING taken.id, taken.token_expires_at;

-- name: IsMemberByEmail :one
SELECT EXISTS (
    SELECT 1
    FROM memberships m
    JOIN users u ON u.id = m.user_id
    WHERE m.organization_id = $1 AND u.email = $2
);

-- name: GetOrganizationName :one
SELECT name
FROM organizations
WHERE id = $1;

-- name: GetUserAddress :one
SELECT email, email_verified_at
FROM users
WHERE id = $1;
