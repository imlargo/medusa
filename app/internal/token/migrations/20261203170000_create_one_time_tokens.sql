-- +goose Up
SET lock_timeout = '5s';

-- The tokens that travel in a mailed link, such as a password reset, stored
-- by the SHA-256 of their value. A user has one per purpose: a new one
-- replaces it.
CREATE TABLE one_time_tokens (
    hash       text PRIMARY KEY,
    purpose    text        NOT NULL,
    user_id    bigint      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX one_time_tokens_owner ON one_time_tokens (user_id, purpose);
CREATE INDEX one_time_tokens_expires_at ON one_time_tokens (expires_at);

-- +goose Down
DROP TABLE one_time_tokens;
