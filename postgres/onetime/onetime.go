// Package onetime keeps values that are read once, in Postgres: a ticket
// that opens a stream, a sign-in in progress, a code that is traded for a
// session. Every replica sees them, so the request that takes a value may
// land on another replica than the one that put it. It is the store of
// such values for a deployment without Redis, whose battery has the same
// one as redis.OneTime:
//
//	tickets := auth.NewTickets(onetime.New(pool, "stream.tickets"), "stream", auth.DefaultTicketTTL)
//
// The store owns one table, medusa_one_time. [Install] creates it, next to
// the application's migrations. A value nobody took stays until [Purge]
// deletes it: run it from a periodic job, every few minutes when a route
// anyone can call puts values.
//
// The store uses the conn it was built with, never the transaction a
// context carries: a value is put for another request to take, whatever
// the work around it rolls back. Build it with the pool: on a transaction
// no other replica sees a value before the commit.
package onetime

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"strings"
	"time"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/internal/install"
)

//go:embed schema.sql
var schema string

// installLock serializes Install across the replicas of a deploy.
const installLock = "medusa_one_time_install"

// Install creates the table. Every statement is idempotent: run it on every
// deploy, in the migration step.
func Install(ctx context.Context, conn postgres.Conn) error {
	if err := install.Run(ctx, conn, installLock, schema, install.LockTimeout); err != nil {
		return fmt.Errorf("onetime: install schema: %w", err)
	}
	return nil
}

// Store keeps values until they are taken, once. It has the methods of the
// auth battery's TicketStore.
type Store struct {
	conn   postgres.Conn
	prefix string
}

// New keeps values in the database behind conn, usually the pool, apart
// from those of every store with another prefix. It panics on a prefix that
// is empty or holds a NUL, which is a wiring mistake: the NUL is what parts
// the prefix from the key.
func New(conn postgres.Conn, prefix string) *Store {
	if prefix == "" {
		panic("onetime: New needs a prefix")
	}
	if strings.ContainsRune(prefix, 0) {
		panic("onetime: the prefix holds a NUL")
	}
	return &Store{conn: conn, prefix: prefix}
}

// stored is what a key is kept under. A key is often the secret a client
// presents, so the table holds its hash: reading the table gives nobody a
// value to present.
func (s *Store) stored(key string) []byte {
	sum := sha256.Sum256([]byte(s.prefix + "\x00" + key))
	return sum[:]
}

// Put stores value under key for ttl, replacing what was there. A ttl that
// is not positive is an error: a value that never expires and is never
// taken would stay forever.
func (s *Store) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("onetime: put under %s: the ttl must be positive, got %s", s.prefix, ttl)
	}
	// An empty value is stored as one, not as NULL.
	if value == nil {
		value = []byte{}
	}
	_, err := s.conn.Exec(ctx, `
		INSERT INTO medusa_one_time (key, value, expires_at)
		VALUES ($1, $2, now() + make_interval(secs => $3))
		ON CONFLICT (key) DO UPDATE
		SET value = EXCLUDED.value, expires_at = EXCLUDED.expires_at`,
		s.stored(key), value, ttl.Seconds())
	if err != nil {
		return fmt.Errorf("onetime: put under %s: %w", s.prefix, err)
	}
	return nil
}

// Take returns the value under key and removes it, in one statement: of
// two calls at once at most one gets it. found is false for a key that is
// unknown, expired or already taken.
func (s *Store) Take(ctx context.Context, key string) (value []byte, found bool, err error) {
	// The row goes whether it is in time or not: an expired one is of no
	// use to anyone.
	var live bool
	err = s.conn.QueryRow(ctx, `
		DELETE FROM medusa_one_time
		WHERE key = $1
		RETURNING value, expires_at > now()`,
		s.stored(key)).Scan(&value, &live)
	if postgres.IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("onetime: take under %s: %w", s.prefix, err)
	}
	if !live {
		return nil, false, nil
	}
	return value, true, nil
}

// Purge deletes the values past their time, of every store in the database
// behind conn, and reports how many. They could not be taken any more; this
// gives the space back.
func Purge(ctx context.Context, conn postgres.Conn) (int64, error) {
	tag, err := conn.Exec(ctx, "DELETE FROM medusa_one_time WHERE expires_at <= now()")
	if err != nil {
		return 0, fmt.Errorf("onetime: purge: %w", err)
	}
	return tag.RowsAffected(), nil
}
