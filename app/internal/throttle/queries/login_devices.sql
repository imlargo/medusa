-- name: LoginDeviceExists :one
SELECT EXISTS (
    SELECT 1
    FROM login_devices
    WHERE token_hash = $1 AND key = $2 AND expires_at > $3
);

-- name: InsertLoginDevice :exec
INSERT INTO login_devices (token_hash, key, expires_at)
VALUES ($1, $2, $3)
ON CONFLICT (token_hash) DO NOTHING;

-- name: ExtendLoginDevice :exec
UPDATE login_devices
SET expires_at = $3
WHERE token_hash = $1 AND key = $2;

-- name: TrimLoginDevices :exec
-- Keeps the devices of an account that expire last, and deletes the rest.
DELETE FROM login_devices
WHERE login_devices.key = sqlc.arg(key)
AND login_devices.token_hash NOT IN (
    SELECT kept.token_hash
    FROM login_devices kept
    WHERE kept.key = sqlc.arg(key)
    ORDER BY kept.expires_at DESC, kept.token_hash
    LIMIT sqlc.arg(keep)
);

-- name: DeleteLoginDevicesOfKey :exec
DELETE FROM login_devices
WHERE key = $1;

-- name: MoveLoginDevices :exec
UPDATE login_devices
SET key = sqlc.arg(to_key)
WHERE key = sqlc.arg(from_key);

-- name: DeleteExpiredLoginDevices :execrows
-- A row a reset, a change of password or a sign-in holds is skipped, and
-- deleted by the next run: the purge never waits for one, so it cannot
-- make one of them fail in a deadlock.
DELETE FROM login_devices
WHERE token_hash IN (
    SELECT expired.token_hash
    FROM login_devices expired
    WHERE expired.expires_at < $1
    ORDER BY expired.token_hash
    LIMIT $2
    FOR UPDATE SKIP LOCKED
);
