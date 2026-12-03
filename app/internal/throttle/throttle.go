// Package throttle slows the sign-ins of an account after several failed in
// a row. The rate limiter counts per client address, which does nothing
// against passwords tried from thousands of addresses; this counts per
// account, wherever the attempts come from.
//
// Counting per account alone would let anyone keep an owner out by guessing
// without pause. So a client that signed in to the account holds a device
// token, and the sign-ins that present it are counted apart from those of
// everyone else: the guesses of a stranger do not make it wait.
package throttle

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/imlargo/medusa/postgres"

	"github.com/imlargo/medusa/app/internal/throttle/internal/db"
)

const (
	// FreeAttempts is how many sign-ins in a row an account may fail before
	// the next one has to wait.
	FreeAttempts = 5

	// MaxDelay is the longest an account waits between two attempts. It is
	// never locked for longer: an attacker can slow the owner down, not
	// keep the owner out.
	MaxDelay = 15 * time.Minute

	// baseDelay is the wait after the last free attempt. Each failure after
	// it doubles the wait.
	baseDelay = time.Second

	// Quiet is how long without an attempt until the count starts over.
	// It has to be long: with an hour, failing 14 times and then waiting
	// the hour out gives about 290 guesses a day, three times what the
	// longest wait allows. With a day the wait is always the cheaper way.
	Quiet = 24 * time.Hour

	// DeviceTTL is how long a client is known to an account after its last
	// sign-in to it.
	DeviceTTL = 90 * 24 * time.Hour

	// MaxDevices is how many clients an account keeps. Each is a count of
	// its own, so each one that is stolen is as many guesses again. Two
	// first sign-ins that commit at the same moment can leave one more,
	// until the next one trims it.
	MaxDevices = 10

	// MaxDeviceToken is the longest device token a client can present.
	MaxDeviceToken = 128

	// deviceTokenBytes is the size of a device token before it is encoded:
	// nobody guesses 256 random bits.
	deviceTokenBytes = 32

	// purgeBatch is how many stale counts one statement deletes.
	purgeBatch = 5000
)

// Delay is how long an account waits for its next attempt after failures
// failed ones in a row: nothing for the first FreeAttempts, then one
// second, doubling with each failure up to MaxDelay.
func Delay(failures int64) time.Duration {
	if failures < FreeAttempts {
		return 0
	}
	doublings := failures - FreeAttempts
	// Past this the doubling is over MaxDelay, and far past it it would
	// overflow.
	if doublings >= 10 {
		return MaxDelay
	}
	return min(baseDelay<<doublings, MaxDelay)
}

// Throttle counts the failed sign-ins of each account.
type Throttle struct {
	pool postgres.Conn
	now  func() time.Time
}

// Option configures a Throttle.
type Option func(*Throttle)

// WithClock replaces the clock, for tests that cannot wait.
func WithClock(now func() time.Time) Option {
	return func(t *Throttle) { t.now = now }
}

// New counts in the database behind pool, so every replica sees the same
// count.
func New(pool postgres.Conn, opts ...Option) *Throttle {
	t := &Throttle{pool: pool, now: time.Now}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// keyOf is what an account is counted under: the hash of its normalized
// email. It gives every key one length and keeps the addresses that were
// tried out of a casual read of the table; it hides none from someone with
// a list of addresses to hash.
func keyOf(email string) string {
	return hashOf(email)
}

func hashOf(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Turn is the answer to one sign-in that asked to try a password.
type Turn struct {
	// Allowed says the password may be tried now. false means the count
	// the sign-in belongs to is waiting after too many failures.
	Allowed bool

	// Known says the sign-in presented the device token of a client that
	// signed in to the account before, and is counted with that client
	// alone.
	Known bool

	account string
	// count is the key the sign-in is counted under: the account's for a
	// stranger, one of its own for each known client.
	count string
	// device is the hash of the token a known client presented.
	device string
}

// Attempt says whether a sign-in of the account with email may be tried
// now, and counts it as failed until Succeeded says otherwise: counting
// first is what makes attempts sent at the same moment take turns instead
// of all passing before any is counted.
//
// device is the token the client holds from an earlier sign-in, or empty.
// One that belongs to the account puts the sign-in in a count of that
// client alone; any other, a token of another account included, counts
// with the strangers.
//
// A Turn that is not Allowed was not counted, so trying during the wait
// does not make it longer. email is the normalized address, of an account
// or of nobody: both are counted alike, so the answer says nothing about
// which emails have accounts.
func (t *Throttle) Attempt(ctx context.Context, email, device string) (Turn, error) {
	turn := Turn{account: keyOf(email)}
	turn.count = turn.account

	err := postgres.Transact(ctx, t.pool, func(ctx context.Context) error {
		if device != "" && len(device) <= MaxDeviceToken {
			hash := hashOf(device)
			known, err := db.New(postgres.ConnFrom(ctx, t.pool)).LoginDeviceExists(ctx, db.LoginDeviceExistsParams{
				TokenHash: hash,
				Key:       turn.account,
				ExpiresAt: pgtype.Timestamptz{Time: t.now(), Valid: true},
			})
			if err != nil {
				return err
			}
			if known {
				turn.Known, turn.device = true, hash
				turn.count = hashOf(turn.account + ":" + hash)
			}
		}
		return t.take(ctx, &turn)
	})
	if err != nil {
		return Turn{}, fmt.Errorf("count a sign-in attempt: %w", err)
	}
	return turn, nil
}

// Reauth is Attempt for a caller that is already signed in to the account
// with email and is asked for its password again, before a change that
// takes the account over. Those guesses have a count of their own, one per
// account: a stolen access token tries passwords no faster than a stranger
// does, and the guesses of strangers do not stop the owner from changing a
// password, nor does the owner's success give them attempts back.
func (t *Throttle) Reauth(ctx context.Context, email string) (Turn, error) {
	turn := Turn{account: keyOf(email)}
	turn.count = hashOf(turn.account + ":reauth")

	err := postgres.Transact(ctx, t.pool, func(ctx context.Context) error {
		return t.take(ctx, &turn)
	})
	if err != nil {
		return Turn{}, fmt.Errorf("count a password check: %w", err)
	}
	return turn, nil
}

// take counts one attempt under turn.count, or leaves it uncounted and not
// Allowed when that count is waiting. It runs in a transaction, which holds
// the count's row until it ends.
func (t *Throttle) take(ctx context.Context, turn *Turn) error {
	now := t.now()
	queries := db.New(postgres.ConnFrom(ctx, t.pool))

	row, err := queries.LockLoginAttempts(ctx, db.LockLoginAttemptsParams{
		Key:          turn.count,
		LastFailedAt: pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		return err
	}

	failures := row.Failures
	if now.Sub(row.LastFailedAt.Time) >= Quiet {
		failures = 0
	}
	// Only a count that has a wait is compared with the clock: the last
	// failure may carry the time of a replica whose clock is ahead of this
	// one, and a free attempt must not be refused for that.
	if wait := Delay(failures); wait > 0 && now.Before(row.LastFailedAt.Time.Add(wait)) {
		return nil
	}

	turn.Allowed = true
	return queries.SetLoginAttempts(ctx, db.SetLoginAttemptsParams{
		Key:          turn.count,
		Failures:     failures + 1,
		LastFailedAt: pgtype.Timestamptz{Time: now, Valid: true},
	})
}

// Succeeded forgets the failures turn was counted with: the sign-in had the
// right password. A known client stays known for DeviceTTL more; one the
// account did not know becomes known with Remember.
//
// The failures of the account's other counts stay: a known client that
// signs in gives the strangers no attempts back.
func (t *Throttle) Succeeded(ctx context.Context, turn Turn) error {
	queries := db.New(postgres.ConnFrom(ctx, t.pool))
	if err := queries.DeleteLoginAttempts(ctx, turn.count); err != nil {
		return fmt.Errorf("forget the sign-in attempts: %w", err)
	}
	if !turn.Known {
		return nil
	}

	err := queries.ExtendLoginDevice(ctx, db.ExtendLoginDeviceParams{
		TokenHash: turn.device,
		Key:       turn.account,
		ExpiresAt: pgtype.Timestamptz{Time: t.now().Add(DeviceTTL), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("keep the sign-in device: %w", err)
	}
	return nil
}

// Remember makes a client known to the account with email, the normalized
// address, and returns the device token that client presents with its next
// sign-ins. It is for a client that just proved the password: after a
// sign-in that was not Known, or the registration. Call it in the
// transaction that creates the session, so a reset that ends the session
// also forgets the client.
func (t *Throttle) Remember(ctx context.Context, email string) (string, error) {
	raw := make([]byte, deviceTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("make a device token: %w", err)
	}
	device := base64.RawURLEncoding.EncodeToString(raw)
	if err := t.store(ctx, keyOf(email), device); err != nil {
		return "", err
	}
	return device, nil
}

// store keeps device as a client of account, and drops the account's
// oldest ones past MaxDevices.
func (t *Throttle) store(ctx context.Context, account, device string) error {
	err := postgres.Transact(ctx, t.pool, func(ctx context.Context) error {
		queries := db.New(postgres.ConnFrom(ctx, t.pool))
		err := queries.InsertLoginDevice(ctx, db.InsertLoginDeviceParams{
			TokenHash: hashOf(device),
			Key:       account,
			ExpiresAt: pgtype.Timestamptz{Time: t.now().Add(DeviceTTL), Valid: true},
		})
		if err != nil {
			return err
		}
		return queries.TrimLoginDevices(ctx, db.TrimLoginDevicesParams{Key: account, Keep: MaxDevices})
	})
	if err != nil {
		return fmt.Errorf("keep the sign-in device: %w", err)
	}
	return nil
}

// Forget makes every client the account with email knew a stranger again.
// It is for a change of password by a signed-in owner: whoever had the old
// one may hold a device token.
func (t *Throttle) Forget(ctx context.Context, email string) error {
	if err := db.New(postgres.ConnFrom(ctx, t.pool)).DeleteLoginDevicesOfKey(ctx, keyOf(email)); err != nil {
		return fmt.Errorf("forget the sign-in devices: %w", err)
	}
	return nil
}

// Moved is for an account whose address changed from one email to another:
// the clients it knew stay known under the new address. Whatever was known
// under that address before is forgotten first, and nothing stays under
// the old one, which is free for someone else to register. The counts of
// failures are not moved: each starts over at the new address. Call it in
// the transaction that changes the address.
func (t *Throttle) Moved(ctx context.Context, from, to string) error {
	queries := db.New(postgres.ConnFrom(ctx, t.pool))
	if err := queries.DeleteLoginDevicesOfKey(ctx, keyOf(to)); err != nil {
		return fmt.Errorf("forget the sign-in devices: %w", err)
	}
	err := queries.MoveLoginDevices(ctx, db.MoveLoginDevicesParams{FromKey: keyOf(from), ToKey: keyOf(to)})
	if err != nil {
		return fmt.Errorf("move the sign-in devices: %w", err)
	}
	return nil
}

// Recovered is for an account whose owner proved the address is theirs and
// set a new password. Every client the account knew is forgotten, since
// whoever had the old password may hold one; the strangers' count starts
// over; and proof becomes the device token of the one client that holds
// it, so the owner's next sign-in is counted apart from the guesses that
// are still coming.
//
// proof is a secret that client has, such as the token of the reset link
// it just used. Call it in the transaction that sets the password.
func (t *Throttle) Recovered(ctx context.Context, email, proof string) error {
	account := keyOf(email)
	queries := db.New(postgres.ConnFrom(ctx, t.pool))
	if err := queries.DeleteLoginDevicesOfKey(ctx, account); err != nil {
		return fmt.Errorf("forget the sign-in devices: %w", err)
	}
	if err := queries.DeleteLoginAttempts(ctx, account); err != nil {
		return fmt.Errorf("forget the sign-in attempts: %w", err)
	}
	if proof == "" || len(proof) > MaxDeviceToken {
		return nil
	}
	return t.store(ctx, account, proof)
}

// DeleteStale removes the counts nobody added to for so long that they
// start over anyway, and the devices no sign-in presented for DeviceTTL,
// and returns how many rows there were. It deletes in
// batches, each a statement of its own: emails made up by the thousand
// leave a row each, and one statement over all of them could outlast the
// job that runs it and delete nothing.
func (t *Throttle) DeleteStale(ctx context.Context) (int64, error) {
	before := pgtype.Timestamptz{Time: t.now().Add(-Quiet), Valid: true}
	queries := db.New(postgres.ConnFrom(ctx, t.pool))

	var total int64
	for {
		deleted, err := queries.DeleteStaleLoginAttempts(ctx, db.DeleteStaleLoginAttemptsParams{
			LastFailedAt: before,
			Limit:        purgeBatch,
		})
		if err != nil {
			return total, fmt.Errorf("delete stale sign-in attempts: %w", err)
		}
		total += deleted
		if deleted < purgeBatch {
			break
		}
	}

	expired := pgtype.Timestamptz{Time: t.now(), Valid: true}
	for {
		deleted, err := queries.DeleteExpiredLoginDevices(ctx, db.DeleteExpiredLoginDevicesParams{
			ExpiresAt: expired,
			Limit:     purgeBatch,
		})
		if err != nil {
			return total, fmt.Errorf("delete expired sign-in devices: %w", err)
		}
		total += deleted
		if deleted < purgeBatch {
			return total, nil
		}
	}
}
