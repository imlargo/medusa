-- The one-time store's schema. Every statement is idempotent, so Install
-- can run on every deploy.

CREATE TABLE IF NOT EXISTS medusa_one_time (
    -- The SHA-256 of the store's prefix and the key: a key is often the
    -- secret itself, such as a ticket.
    key        bytea       PRIMARY KEY,
    value      bytea       NOT NULL,
    expires_at timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS medusa_one_time_expires_at ON medusa_one_time (expires_at);
