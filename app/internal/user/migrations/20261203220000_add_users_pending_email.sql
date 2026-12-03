-- +goose Up
SET lock_timeout = '5s';

-- The address an account asked to change to, until the link mailed to it is
-- followed. Null when no change is waiting.
ALTER TABLE users ADD COLUMN pending_email text;

-- +goose Down
SET lock_timeout = '5s';

ALTER TABLE users DROP COLUMN pending_email;
