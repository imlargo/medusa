-- name: CreateFirstRefreshToken :exec
-- The first token of a sign-in: it starts the session.
INSERT INTO refresh_tokens (hash, family, user_id, expires_at, session_started_at, user_agent)
VALUES ($1, $2, $3, $4, now(), $5);

-- name: CreateNextRefreshToken :execrows
-- The token that replaces its parent. It is inserted only while the parent
-- is still there, and the lock makes it wait for a revocation in progress:
-- a session that was revoked after its token was consumed gets no new one.
-- What describes the session is carried forward from the parent.
INSERT INTO refresh_tokens (hash, family, parent, user_id, expires_at, session_started_at, user_agent)
SELECT sqlc.arg(hash)::text, p.family, p.hash, p.user_id, sqlc.arg(expires_at)::timestamptz,
       COALESCE(p.session_started_at, p.created_at),
       COALESCE(sqlc.narg(user_agent)::text, p.user_agent)
FROM refresh_tokens p
WHERE p.hash = sqlc.arg(parent)::text
FOR KEY SHARE;

-- name: ConsumeRefreshToken :one
-- Marks the token as used and says whether it already was, and how long ago,
-- in one statement: the row lock makes two requests with the same token take
-- turns. On a first use it also retires the token's unused siblings, so only
-- one of the tokens issued for the same parent continues.
WITH prior AS (
    SELECT hash, parent, used_at FROM refresh_tokens WHERE refresh_tokens.hash = $1 FOR UPDATE
),
retired AS (
    UPDATE refresh_tokens s
    SET used_at = now()
    FROM prior
    WHERE prior.used_at IS NULL
      AND s.parent = prior.parent
      AND s.hash <> prior.hash
      AND s.used_at IS NULL
)
UPDATE refresh_tokens t
SET used_at = COALESCE(t.used_at, now())
FROM prior
WHERE t.hash = prior.hash
RETURNING t.hash, t.family, t.parent, t.user_id, t.expires_at,
          (prior.used_at IS NOT NULL)::boolean AS reused,
          COALESCE(EXTRACT(EPOCH FROM now() - prior.used_at), 0)::double precision AS used_ago_seconds;

-- name: DeleteRefreshTokenFamily :exec
DELETE FROM refresh_tokens
WHERE family = $1;

-- name: DeleteExpiredRefreshTokens :execrows
DELETE FROM refresh_tokens
WHERE expires_at < now();

-- name: DeleteRefreshTokensOfUser :exec
DELETE FROM refresh_tokens
WHERE user_id = $1;

-- name: ListSessionsOfUser :many
-- One row per session that can still be refreshed: its latest token.
SELECT DISTINCT ON (family)
       family,
       COALESCE(session_started_at, created_at)::timestamptz AS started_at,
       created_at AS last_used_at,
       COALESCE(user_agent, '')::text AS user_agent
FROM refresh_tokens
WHERE user_id = $1 AND expires_at > now()
ORDER BY family, created_at DESC;

-- name: DeleteSessionOfUser :execrows
DELETE FROM refresh_tokens
WHERE family = $1 AND user_id = $2;

-- name: DeleteOtherSessionsOfUser :execrows
DELETE FROM refresh_tokens
WHERE user_id = $1 AND family <> $2;
