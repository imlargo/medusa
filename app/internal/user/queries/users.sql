-- name: CreateUser :one
INSERT INTO users (email, password, created_at, updated_at)
VALUES ($1, $2, now(), now())
RETURNING *;

-- name: CreateVerifiedUser :one
-- An account whose owner already proved the address is theirs, at an
-- identity provider, and that has no password: the empty hash matches none.
INSERT INTO users (email, password, email_verified_at, created_at, updated_at)
VALUES ($1, '', now(), now(), now())
RETURNING *;

-- name: GetUser :one
SELECT * FROM users
WHERE id = $1;

-- name: GetUserByEmail :one
SELECT * FROM users
WHERE email = $1;

-- name: DeleteUser :exec
DELETE FROM users
WHERE id = $1;

-- name: UpdateUserPassword :exec
UPDATE users
SET password = $2, updated_at = now()
WHERE id = $1;

-- name: ReplaceUserPassword :execrows
-- Only while the stored hash is still the one the caller proved to know.
UPDATE users
SET password = sqlc.arg(new_password), updated_at = now()
WHERE id = sqlc.arg(id) AND password = sqlc.arg(old_password);

-- name: LockUserPassword :one
-- The stored hash, read behind any write of it that is in progress: the
-- lock waits for a transaction that is replacing the password.
SELECT password FROM users
WHERE id = $1
FOR SHARE;

-- name: MarkUserEmailVerified :exec
UPDATE users
SET email_verified_at = now(), updated_at = now()
WHERE id = $1 AND email_verified_at IS NULL;

-- name: SetUserPendingEmail :exec
UPDATE users
SET pending_email = sqlc.narg(pending_email), updated_at = now()
WHERE id = sqlc.arg(id);

-- name: RequestUserPendingEmail :execrows
-- Only while the stored hash is still the one the caller proved to know. One
-- statement: a read that locked the row first would make two requests of
-- the same account wait for each other.
UPDATE users
SET pending_email = sqlc.arg(pending_email), updated_at = now()
WHERE id = sqlc.arg(id) AND password = sqlc.arg(password);

-- name: ApplyUserPendingEmail :execrows
-- The address was proven by the link mailed to it, so it is verified.
UPDATE users
SET email = pending_email, pending_email = NULL, email_verified_at = now(), updated_at = now()
WHERE id = sqlc.arg(id) AND pending_email = sqlc.arg(pending_email)::text;

-- name: GetSettledUser :one
-- The account as it is once every write of it in progress has finished.
SELECT * FROM users
WHERE id = $1
FOR SHARE;
