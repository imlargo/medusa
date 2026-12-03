-- +goose Up
SET lock_timeout = '5s';

-- The accounts at identity providers that sign in to a user. A provider
-- names an account by its subject, which never changes; the email is kept
-- as it was when the account was linked, to show, and is never looked up.
CREATE TABLE identities (
    provider   text        NOT NULL,
    subject    text        NOT NULL,
    user_id    bigint      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    email      text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (provider, subject),
    -- One account of each provider per user: which of two would "sign in
    -- with Google" mean.
    CONSTRAINT identities_user_provider UNIQUE (user_id, provider)
);

-- +goose Down
DROP TABLE identities;
