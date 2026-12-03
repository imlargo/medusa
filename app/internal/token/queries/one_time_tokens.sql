-- name: ReplaceOneTimeToken :exec
-- A user has one token per purpose: the new one takes the place of the one
-- before, in one statement, so two requests at once leave one token.
INSERT INTO one_time_tokens (hash, purpose, user_id, expires_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (user_id, purpose) DO UPDATE
SET hash = EXCLUDED.hash, expires_at = EXCLUDED.expires_at, created_at = now();

-- name: TakeOneTimeToken :one
-- Deleting is what makes it single use: of two requests with the same token
-- one deletes the row and the other finds none.
DELETE FROM one_time_tokens
WHERE hash = $1
RETURNING hash, purpose, user_id, expires_at;

-- name: DeleteExpiredOneTimeTokens :execrows
DELETE FROM one_time_tokens
WHERE expires_at < now();
