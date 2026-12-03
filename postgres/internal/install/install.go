// Package install runs the schema of a package of the battery, the way each
// of their Install functions does: once at a time across the replicas of a
// deploy, and without making the application wait behind it.
package install

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// LockTimeout is how long a statement of a schema waits for a lock on a
// table before the installation gives up.
const LockTimeout = 5 * time.Second

// lockNotAvailable is the SQLSTATE of a statement that lock_timeout ended.
const lockNotAvailable = "55P03"

// ErrBusy is returned when a statement waited longer than the timeout for
// a lock that another transaction holds. The transaction of that statement
// was rolled back.
var ErrBusy = errors.New("a table is locked by another transaction; what was not committed is rolled back, run it again")

// Conn is what Run needs: a pool, or a transaction.
type Conn interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Run executes statements in one transaction, after taking the advisory
// lock called lock, which serializes the installations of one schema.
//
// A statement that changes a table waits for its lock behind any
// transaction that is open on it, and every other query on the table then
// waits behind the statement. So each waits at most timeout: past it the
// transaction is rolled back and Run returns an error that wraps [ErrBusy].
// The wait for the advisory lock, behind another replica that is
// installing, is not bounded by it. The timeout bounds waiting for a lock,
// not holding one: an index is built for as long as it takes.
//
// On a conn that is a transaction, Run is a savepoint of it, and the
// timeout stays in force for the rest of that transaction.
func Run(ctx context.Context, conn Conn, lock, statements string, timeout time.Duration) error {
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", strconv.FormatInt(timeout.Milliseconds(), 10)+"ms"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, statements)
		return err
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == lockNotAvailable {
		return fmt.Errorf("%w (waited %s): %w", ErrBusy, timeout, err)
	}
	return err
}
