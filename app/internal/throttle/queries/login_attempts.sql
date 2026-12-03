-- name: LockLoginAttempts :one
-- The count of a key, with its row locked until the transaction ends, so
-- two sign-ins of one account take turns. A key seen for the first time
-- starts at zero.
INSERT INTO login_attempts (key, failures, last_failed_at)
VALUES ($1, 0, $2)
ON CONFLICT (key) DO UPDATE SET key = EXCLUDED.key
RETURNING failures, last_failed_at;

-- name: SetLoginAttempts :exec
UPDATE login_attempts
SET failures = $2, last_failed_at = $3
WHERE key = $1;

-- name: DeleteLoginAttempts :exec
DELETE FROM login_attempts
WHERE key = $1;

-- name: DeleteStaleLoginAttempts :execrows
DELETE FROM login_attempts
WHERE last_failed_at < $1;
