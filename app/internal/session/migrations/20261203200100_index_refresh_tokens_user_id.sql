-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '1h';

-- The sessions of a user are listed and revoked by user.
DROP INDEX CONCURRENTLY IF EXISTS refresh_tokens_user_id;
CREATE INDEX CONCURRENTLY IF NOT EXISTS refresh_tokens_user_id ON refresh_tokens (user_id);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS refresh_tokens_user_id;
