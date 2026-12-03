-- +goose Up
SET lock_timeout = '5s';

-- A tenant: the workspace its members' data belongs to.
CREATE TABLE organizations (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Who belongs to an organization, and as what. A user has one membership
-- per organization. The roles are the application's (org.Role): the
-- database does not list them, so adding one is not a migration.
CREATE TABLE memberships (
    organization_id bigint      NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    user_id         bigint      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role            text        NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (organization_id, user_id)
);

-- The organizations of a user, which every sign-in lists.
CREATE INDEX memberships_user_id ON memberships (user_id, organization_id);

-- +goose Down
DROP TABLE memberships;
DROP TABLE organizations;
