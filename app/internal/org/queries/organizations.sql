-- name: CreateOrganization :one
INSERT INTO organizations (name)
VALUES ($1)
RETURNING id, name, created_at, updated_at;

-- name: GetOrganizationOfUser :one
-- The organization as one of its members sees it. No row for anyone else.
SELECT o.id, o.name, o.created_at, o.updated_at, m.role
FROM memberships m
JOIN organizations o ON o.id = m.organization_id
WHERE m.organization_id = $1 AND m.user_id = $2;

-- name: LockOrganization :one
-- Held until the transaction ends, so two changes to the members of one
-- organization take turns: each sees the owners the other left. NO KEY: a
-- row that references the organization is inserted without waiting for it.
SELECT id
FROM organizations
WHERE id = $1
FOR NO KEY UPDATE;

-- name: RenameOrganization :execrows
UPDATE organizations
SET name = $2, updated_at = now()
WHERE id = $1;

-- name: DeleteOrganization :execrows
DELETE FROM organizations
WHERE id = $1;

-- name: ListOrganizationsOfUser :many
-- cross-tenant: every organization of one user, which is how a user finds
-- the ones to act in.
SELECT o.id, o.name, o.created_at, o.updated_at, m.role
FROM memberships m
JOIN organizations o ON o.id = m.organization_id
WHERE m.user_id = sqlc.arg(user_id) AND m.organization_id > sqlc.arg(after)
ORDER BY m.organization_id
LIMIT sqlc.arg(page_size)::bigint;

-- name: CreateMembership :exec
INSERT INTO memberships (organization_id, user_id, role)
VALUES ($1, $2, $3);

-- name: GetMembershipRole :one
SELECT role
FROM memberships
WHERE organization_id = $1 AND user_id = $2;

-- name: GetMember :one
SELECT m.user_id, u.email, m.role, m.created_at
FROM memberships m
JOIN users u ON u.id = m.user_id
WHERE m.organization_id = $1 AND m.user_id = $2;

-- name: ListMembers :many
SELECT m.user_id, u.email, m.role, m.created_at
FROM memberships m
JOIN users u ON u.id = m.user_id
WHERE m.organization_id = sqlc.arg(organization_id) AND m.user_id > sqlc.arg(after)
ORDER BY m.user_id
LIMIT sqlc.arg(page_size)::bigint;

-- name: SetMembershipRole :execrows
UPDATE memberships
SET role = $3
WHERE organization_id = $1 AND user_id = $2;

-- name: DeleteMembership :execrows
DELETE FROM memberships
WHERE organization_id = $1 AND user_id = $2;

-- name: CountMembersWithRole :one
SELECT count(*)
FROM memberships
WHERE organization_id = $1 AND role = $2;
