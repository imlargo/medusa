// Package throttle slows the sign-ins of an account after several failed in
// a row. The rate limiter counts per client address, which does nothing
// against passwords tried from thousands of addresses; this counts per
// account, wherever the attempts come from.
package throttle

import (
	"context"
	"crypto/sha256"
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
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:])
}

// Attempt says whether a sign-in of the account with email may be tried
// now, and counts it as failed until Succeeded says otherwise: counting
// first is what makes attempts sent at the same moment take turns instead
// of all passing before any is counted.
//
// false means the account is waiting after too many failures. The attempt
// is then not counted, so trying during the wait does not make it longer.
// email is the normalized address, of an account or of nobody: both are
// counted alike, so the answer says nothing about which emails have
// accounts.
func (t *Throttle) Attempt(ctx context.Context, email string) (bool, error) {
	key, now := keyOf(email), t.now()

	allowed := false
	err := postgres.Transact(ctx, t.pool, func(ctx context.Context) error {
		queries := db.New(postgres.ConnFrom(ctx, t.pool))

		row, err := queries.LockLoginAttempts(ctx, db.LockLoginAttemptsParams{
			Key:          key,
			LastFailedAt: pgtype.Timestamptz{Time: now, Valid: true},
		})
		if err != nil {
			return err
		}

		failures := row.Failures
		if now.Sub(row.LastFailedAt.Time) >= Quiet {
			failures = 0
		}
		// Only an account that has a wait is compared with the clock: the
		// last failure may carry the time of a replica whose clock is ahead
		// of this one, and a free attempt must not be refused for that.
		if wait := Delay(failures); wait > 0 && now.Before(row.LastFailedAt.Time.Add(wait)) {
			return nil
		}

		allowed = true
		return queries.SetLoginAttempts(ctx, db.SetLoginAttemptsParams{
			Key:          key,
			Failures:     failures + 1,
			LastFailedAt: pgtype.Timestamptz{Time: now, Valid: true},
		})
	})
	if err != nil {
		return false, fmt.Errorf("count a sign-in attempt: %w", err)
	}
	return allowed, nil
}

// Succeeded forgets the failures of the account with email: its owner
// signed in.
func (t *Throttle) Succeeded(ctx context.Context, email string) error {
	if err := db.New(postgres.ConnFrom(ctx, t.pool)).DeleteLoginAttempts(ctx, keyOf(email)); err != nil {
		return fmt.Errorf("forget the sign-in attempts: %w", err)
	}
	return nil
}

// DeleteStale removes the counts nobody added to for so long that they
// start over anyway, and returns how many there were. It deletes in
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
			return total, nil
		}
	}
}
