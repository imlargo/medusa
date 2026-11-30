// Package idempotency keeps Idempotency-Key results in Postgres. It is the
// store behind the core's middleware.Idempotency:
//
//	keys := idempotency.New(pool)
//	router.Use(middleware.Idempotency(keys, caller))
//
// The store owns one table, medusa_idempotency_keys. [Install] creates it,
// next to the application's migrations. Rows past their time are free keys,
// and [Store.Purge] deletes them: run it from a scheduled job.
//
// The store uses the pool, never the transaction a context carries: a key is
// claimed before the request's work starts and must stay claimed whatever
// that work rolls back.
package idempotency

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/imlargo/medusa/postgres"
)

//go:embed schema.sql
var schema string

// installLock serializes Install across the replicas of a deploy.
const installLock = "medusa_idempotency_install"

// Install creates the keys table. Every statement is idempotent: run it on
// every deploy, in the migration step.
func Install(ctx context.Context, conn postgres.Conn) error {
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", installLock); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
	if err != nil {
		return fmt.Errorf("idempotency: install schema: %w", err)
	}
	return nil
}

// Store keeps keys and responses. It has the methods of the core's
// middleware.IdempotencyStore.
type Store struct {
	conn postgres.Conn
}

// New keeps keys in the database behind conn, usually the pool.
func New(conn postgres.Conn) *Store {
	return &Store{conn: conn}
}

// claimAttempts bounds Claim when the row it lost to keeps disappearing
// before it can be read.
const claimAttempts = 3

// Claim takes the key for owner, for at most lock, and reports claimed. A key
// is free when it has no row, or when its row is past its time.
//
// When the key is taken, it reports the fingerprint it was taken with and the
// stored response, which is nil while the request that took it is running.
func (s *Store) Claim(ctx context.Context, scope, key, owner, fingerprint string, lock time.Duration) (claimed bool, storedFingerprint string, response []byte, err error) {
	for range claimAttempts {
		// One statement decides: two requests with the same key cannot both
		// insert, and only one can take over an expired row.
		tag, err := s.conn.Exec(ctx, `
			INSERT INTO medusa_idempotency_keys AS k (scope, key, owner, fingerprint, expires_at)
			VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5))
			ON CONFLICT (scope, key) DO UPDATE
			SET owner = EXCLUDED.owner, fingerprint = EXCLUDED.fingerprint, response = NULL,
			    expires_at = EXCLUDED.expires_at, created_at = now()
			WHERE k.expires_at <= now()`,
			scope, key, owner, fingerprint, lock.Seconds())
		if err != nil {
			return false, "", nil, fmt.Errorf("idempotency: claim: %w", err)
		}
		if tag.RowsAffected() == 1 {
			return true, "", nil, nil
		}

		err = s.conn.QueryRow(ctx,
			"SELECT fingerprint, response FROM medusa_idempotency_keys WHERE scope = $1 AND key = $2",
			scope, key).Scan(&storedFingerprint, &response)
		if err == nil {
			return false, storedFingerprint, response, nil
		}
		if !postgres.IsNoRows(err) {
			return false, "", nil, fmt.Errorf("idempotency: read the claimed key: %w", err)
		}
		// Released between the two statements: the key is free again.
	}
	return false, "", nil, errors.New("idempotency: claim: the key changed hands on every attempt")
}

// Complete stores the response of the key owner claimed, for keep. It does
// nothing when owner no longer holds the key: its lock ended and another
// request took it.
func (s *Store) Complete(ctx context.Context, scope, key, owner string, response []byte, keep time.Duration) error {
	if response == nil {
		// NULL means running: a finished request always has a value.
		response = []byte{}
	}
	_, err := s.conn.Exec(ctx, `
		UPDATE medusa_idempotency_keys
		SET response = $4, expires_at = now() + make_interval(secs => $5)
		WHERE scope = $1 AND key = $2 AND owner = $3 AND response IS NULL`,
		scope, key, owner, response, keep.Seconds())
	if err != nil {
		return fmt.Errorf("idempotency: complete: %w", err)
	}
	return nil
}

// Release frees the key owner claimed, so the next request with it runs. It
// does nothing when owner no longer holds the key, or has completed it.
func (s *Store) Release(ctx context.Context, scope, key, owner string) error {
	_, err := s.conn.Exec(ctx, `
		DELETE FROM medusa_idempotency_keys
		WHERE scope = $1 AND key = $2 AND owner = $3 AND response IS NULL`,
		scope, key, owner)
	if err != nil {
		return fmt.Errorf("idempotency: release: %w", err)
	}
	return nil
}

// Purge deletes the rows past their time and reports how many. They are
// already free keys; this only gives the space back.
func (s *Store) Purge(ctx context.Context) (int64, error) {
	tag, err := s.conn.Exec(ctx, "DELETE FROM medusa_idempotency_keys WHERE expires_at <= now()")
	if err != nil {
		return 0, fmt.Errorf("idempotency: purge: %w", err)
	}
	return tag.RowsAffected(), nil
}
