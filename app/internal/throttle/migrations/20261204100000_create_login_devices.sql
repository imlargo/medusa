-- +goose Up
SET lock_timeout = '5s';

-- The clients an account signed in from. A sign-in that presents the token
-- of one is counted apart from the sign-ins of strangers, so the guesses of
-- someone else do not make the owner wait. Only the hash of the token is
-- kept, and the account is the hash of its email, as in login_attempts.
CREATE TABLE login_devices (
    token_hash text PRIMARY KEY,
    key        text        NOT NULL,
    expires_at timestamptz NOT NULL
);

CREATE INDEX login_devices_key ON login_devices (key);
CREATE INDEX login_devices_expires_at ON login_devices (expires_at);

-- +goose Down
DROP TABLE login_devices;
