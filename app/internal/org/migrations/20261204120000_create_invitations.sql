-- +goose Up
SET lock_timeout = '5s';

-- An invitation to join an organization, sent to an address that may have
-- no account yet. It is a row until it is accepted, declined, revoked or
-- purged after it expired: an address has one per organization.
--
-- The link mailed to the address carries a token, stored here by its hash.
-- A new mail replaces it, and the one before stops working.
CREATE TABLE invitations (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    organization_id  bigint      NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    email            text        NOT NULL,
    role             text        NOT NULL,
    invited_by       bigint      REFERENCES users (id) ON DELETE SET NULL,
    token_hash       text,
    token_expires_at timestamptz,
    expires_at       timestamptz NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT invitations_organization_email UNIQUE (organization_id, email)
);

CREATE UNIQUE INDEX invitations_token_hash ON invitations (token_hash);
CREATE INDEX invitations_expires_at ON invitations (expires_at);
-- For the SET NULL of a user who is deleted.
CREATE INDEX invitations_invited_by ON invitations (invited_by);

-- +goose Down
DROP TABLE invitations;
