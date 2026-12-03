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

	// quiet is how long without an attempt until the count starts over.
	quiet = time.Hour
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
// email, so the table holds no address.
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
		if now.Sub(row.LastFailedAt.Time) >= quiet {
			failures = 0
		}
		if now.Before(row.LastFailedAt.Time.Add(Delay(failures))) {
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
// start over anyway, and returns how many there were.
func (t *Throttle) DeleteStale(ctx context.Context) (int64, error) {
	before := pgtype.Timestamptz{Time: t.now().Add(-quiet), Valid: true}
	deleted, err := db.New(postgres.ConnFrom(ctx, t.pool)).DeleteStaleLoginAttempts(ctx, before)
	if err != nil {
		return 0, fmt.Errorf("delete stale sign-in attempts: %w", err)
	}
	return deleted, nil
}
