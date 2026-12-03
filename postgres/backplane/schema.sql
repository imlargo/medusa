-- The websocket backplane's schema. Every statement is idempotent, so
-- Install can run on every deploy.
--
-- Both tables are UNLOGGED: what they hold lasts seconds and is rebuilt by
-- the hubs. A claim is written again at its next renewal and a message that
-- is lost is one the hub already treats as lost, so neither is worth a
-- write to the log at every renewal. After a crash of the server, and on a
-- replica that was promoted, they start empty.

CREATE UNLOGGED TABLE IF NOT EXISTS medusa_ws_claims (
    backplane  text        NOT NULL,
    key        text        NOT NULL,
    -- The connection that holds the key: a string its hub made up.
    holder     text        NOT NULL,
    -- Who held the key before the last claim took it, for that claim to
    -- return. Empty when nobody did.
    previous   text        NOT NULL DEFAULT '',
    -- From when the key is nobody's.
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (backplane, key)
);

-- No index on expires_at, here or on the messages: the purge reads tables of
-- hundreds of rows once a minute, and an index on a column every renewal
-- changes would make each of them write to it.

-- A message too long for a notification waits here for the replica it is
-- for, which is told its id and deletes the row as it reads it.
CREATE UNLOGGED TABLE IF NOT EXISTS medusa_ws_messages (
    id         bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    payload    bytea       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
