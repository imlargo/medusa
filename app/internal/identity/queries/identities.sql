-- name: CreateIdentity :one
INSERT INTO identities (provider, subject, user_id, email)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: DeleteUserIdentities :exec
DELETE FROM identities
WHERE user_id = $1;

-- name: GetIdentity :one
SELECT * FROM identities
WHERE provider = $1 AND subject = $2;
