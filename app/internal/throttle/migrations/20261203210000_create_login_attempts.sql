-- +goose Up
SET lock_timeout = '5s';

-- Sign-ins of an account that did not succeed, in a row. The key is the
-- hash of the email that was tried, so an address that has no account is
-- counted like any other and is not kept.
CREATE TABLE login_attempts (
    key            text PRIMARY KEY,
    failures       bigint      NOT NULL,
    last_failed_at timestamptz NOT NULL
);

CREATE INDEX login_attempts_last_failed_at ON login_attempts (last_failed_at);

-- +goose Down
DROP TABLE login_attempts;
