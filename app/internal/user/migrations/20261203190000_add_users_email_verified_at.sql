-- +goose Up
SET lock_timeout = '5s';

-- When the owner of the account proved the address is theirs, by following
-- the link mailed to it. NULL until then, and for every account that
-- existed before this column.
ALTER TABLE users ADD COLUMN email_verified_at timestamptz;

-- +goose Down
SET lock_timeout = '5s';

ALTER TABLE users DROP COLUMN email_verified_at;
