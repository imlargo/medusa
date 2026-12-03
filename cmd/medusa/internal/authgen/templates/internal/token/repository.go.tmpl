// Package token stores the one-time tokens that travel in mailed links: a
// password reset, the verification of an address. The rules of issuing and
// redeeming them are the auth battery's (auth.OneTimeTokens); this is its
// storage.
package token

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/postgres"

	"github.com/imlargo/medusa/app/internal/token/internal/db"
)

// Repository is the auth.OneTimeTokenStore of the app. A token's subject is
// the ID of its user.
type Repository struct {
	pool postgres.Conn
}

var _ auth.OneTimeTokenStore = (*Repository)(nil)

// NewRepository stores one-time tokens in the database behind pool.
func NewRepository(pool postgres.Conn) *Repository {
	return &Repository{pool: pool}
}

// queries runs on the transaction ctx carries, or on the pool.
func (r *Repository) queries(ctx context.Context) *db.Queries {
	return db.New(postgres.ConnFrom(ctx, r.pool))
}

// Replace stores token in the place of the one its user had for the same
// purpose.
func (r *Repository) Replace(ctx context.Context, token auth.OneTimeToken) error {
	userID, err := strconv.ParseInt(token.Subject, 10, 64)
	if err != nil {
		return fmt.Errorf("replace one-time token: subject %q is not a user ID", token.Subject)
	}

	err = r.queries(ctx).ReplaceOneTimeToken(ctx, db.ReplaceOneTimeTokenParams{
		Hash:      token.Hash,
		Purpose:   token.Purpose,
		UserID:    userID,
		ExpiresAt: pgtype.Timestamptz{Time: token.ExpiresAt, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("replace one-time token: %w", err)
	}
	return nil
}

// Take removes the token with hash and returns it. An unknown hash is
// auth.ErrOneTimeTokenNotFound.
func (r *Repository) Take(ctx context.Context, hash string) (auth.OneTimeToken, error) {
	row, err := r.queries(ctx).TakeOneTimeToken(ctx, hash)
	if postgres.IsNoRows(err) {
		return auth.OneTimeToken{}, auth.ErrOneTimeTokenNotFound
	}
	if err != nil {
		return auth.OneTimeToken{}, fmt.Errorf("take one-time token: %w", err)
	}

	return auth.OneTimeToken{
		Hash:      row.Hash,
		Purpose:   row.Purpose,
		Subject:   strconv.FormatInt(row.UserID, 10),
		ExpiresAt: row.ExpiresAt.Time,
	}, nil
}

// DeleteExpired removes the tokens whose time has passed and returns how
// many there were. Expired tokens are already refused; this keeps the table
// from holding the ones nobody used.
func (r *Repository) DeleteExpired(ctx context.Context) (int64, error) {
	deleted, err := r.queries(ctx).DeleteExpiredOneTimeTokens(ctx)
	if err != nil {
		return 0, fmt.Errorf("delete expired one-time tokens: %w", err)
	}
	return deleted, nil
}
