-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '5s';
DROP INDEX CONCURRENTLY IF EXISTS refresh_tokens_created_at;
CREATE INDEX CONCURRENTLY IF NOT EXISTS refresh_tokens_created_at ON refresh_tokens (created_at);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS refresh_tokens_created_at;
