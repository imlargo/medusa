-- +goose no transaction
-- +goose Up
SET lock_timeout = '1h';
DROP INDEX CONCURRENTLY IF EXISTS refresh_tokens_created_at;
CREATE INDEX CONCURRENTLY IF NOT EXISTS refresh_tokens_created_at ON refresh_tokens (created_at);

-- +goose down
DROP TABLE refresh_tokens;
