-- +goose Up
SET lock_timeout = '5s';

-- What a user sees of a session: when the sign-in happened and from what.
-- Every token of a family carries them forward, so the family's latest
-- token describes the session. NULL on the tokens issued before this.
ALTER TABLE refresh_tokens ADD COLUMN session_started_at timestamptz;
ALTER TABLE refresh_tokens ADD COLUMN user_agent text;

-- +goose Down
SET lock_timeout = '5s';

ALTER TABLE refresh_tokens DROP COLUMN user_agent;
ALTER TABLE refresh_tokens DROP COLUMN session_started_at;
