-- The idempotency store's schema. Every statement is idempotent, so Install
-- can run on every deploy.

CREATE TABLE IF NOT EXISTS medusa_idempotency_keys (
    scope       text        NOT NULL,
    key         text        NOT NULL,
    -- Who holds the key while its request runs.
    owner       text        NOT NULL,
    fingerprint text        NOT NULL,
    -- NULL while the request runs.
    response    bytea,
    -- Running: when another request may take the key. Finished: when the
    -- response is forgotten.
    expires_at  timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, key)
);

CREATE INDEX IF NOT EXISTS medusa_idempotency_keys_expires_at ON medusa_idempotency_keys (expires_at);
