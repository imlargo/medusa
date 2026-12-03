// Package session stores refresh tokens: one row per token, grouped by the
// sign-in they descend from. The rules of issuing and rotating them are the
// auth battery's (auth.Refresher); this is its storage.
package session

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/postgres"

	"github.com/imlargo/medusa/app/internal/session/internal/db"
)

// Repository is the auth.RefreshStore of the app. A token's subject is the
// ID of its user.
type Repository struct {
	pool postgres.Conn
}

var _ auth.RefreshStore = (*Repository)(nil)

// NewRepository stores refresh tokens in the database behind pool.
func NewRepository(pool postgres.Conn) *Repository {
	return &Repository{pool: pool}
}

// queries runs on the transaction ctx carries, or on the pool.
func (r *Repository) queries(ctx context.Context) *db.Queries {
	return db.New(postgres.ConnFrom(ctx, r.pool))
}

// Create stores token. The first token of a sign-in starts its session; one
// that replaces a parent is stored only while the parent is still there,
// and is auth.ErrRefreshTokenNotFound otherwise: the session was revoked
// while the refresh was in flight.
func (r *Repository) Create(ctx context.Context, token auth.RefreshToken) error {
	expiresAt := pgtype.Timestamptz{Time: token.ExpiresAt, Valid: true}
	// Empty when the caller did not say: the session keeps what it had.
	userAgent := pgtype.Text{String: userAgentFrom(ctx), Valid: userAgentFrom(ctx) != ""}

	if token.Parent != "" {
		created, err := r.queries(ctx).CreateNextRefreshToken(ctx, db.CreateNextRefreshTokenParams{
			Hash:      token.Hash,
			ExpiresAt: expiresAt,
			UserAgent: userAgent,
			Parent:    token.Parent,
		})
		if err != nil {
			return fmt.Errorf("create refresh token: %w", err)
		}
		if created == 0 {
			return auth.ErrRefreshTokenNotFound
		}
		return nil
	}

	userID, err := strconv.ParseInt(token.Subject, 10, 64)
	if err != nil {
		return fmt.Errorf("create refresh token: subject %q is not a user ID", token.Subject)
	}
	err = r.queries(ctx).CreateFirstRefreshToken(ctx, db.CreateFirstRefreshTokenParams{
		Hash:      token.Hash,
		Family:    token.Family,
		UserID:    userID,
		ExpiresAt: expiresAt,
		UserAgent: userAgent,
	})
	if err != nil {
		return fmt.Errorf("create refresh token: %w", err)
	}
	return nil
}

// Consume marks the token with hash as used, retires its unused siblings,
// and reports whether it already was used and how long ago, by the
// database's clock. An unknown hash is auth.ErrRefreshTokenNotFound.
func (r *Repository) Consume(ctx context.Context, hash string) (auth.ConsumedToken, error) {
	row, err := r.queries(ctx).ConsumeRefreshToken(ctx, hash)
	if postgres.IsNoRows(err) {
		return auth.ConsumedToken{}, auth.ErrRefreshTokenNotFound
	}
	if err != nil {
		return auth.ConsumedToken{}, fmt.Errorf("consume refresh token: %w", err)
	}

	return auth.ConsumedToken{
		RefreshToken: auth.RefreshToken{
			Hash:      row.Hash,
			Family:    row.Family,
			Parent:    row.Parent.String,
			Subject:   strconv.FormatInt(row.UserID, 10),
			ExpiresAt: row.ExpiresAt.Time,
		},
		Reused:  row.Reused,
		UsedAgo: time.Duration(row.UsedAgoSeconds * float64(time.Second)),
	}, nil
}

// RevokeFamily removes every token of family.
func (r *Repository) RevokeFamily(ctx context.Context, family string) error {
	if err := r.queries(ctx).DeleteRefreshTokenFamily(ctx, family); err != nil {
		return fmt.Errorf("revoke refresh token family: %w", err)
	}
	return nil
}

// RevokeUser removes every token of the user: every session, on every
// device, ends at its next refresh. It is for when the account's credential
// changed and whoever held the old one must not stay signed in.
func (r *Repository) RevokeUser(ctx context.Context, userID int64) error {
	if err := r.queries(ctx).DeleteRefreshTokensOfUser(ctx, userID); err != nil {
		return fmt.Errorf("revoke the refresh tokens of user %d: %w", userID, err)
	}
	return nil
}

// List returns the sessions of the user that can still be refreshed, the
// most recently used first.
func (r *Repository) List(ctx context.Context, userID int64) ([]Session, error) {
	rows, err := r.queries(ctx).ListSessionsOfUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list the sessions of user %d: %w", userID, err)
	}

	sessions := make([]Session, len(rows))
	for i, row := range rows {
		sessions[i] = Session{
			ID:         row.Family,
			StartedAt:  row.StartedAt.Time,
			LastUsedAt: row.LastUsedAt.Time,
			UserAgent:  row.UserAgent,
		}
	}
	slices.SortFunc(sessions, func(a, b Session) int { return b.LastUsedAt.Compare(a.LastUsedAt) })
	return sessions, nil
}

// Revoke ends one session of the user. A session the user does not have is
// ErrNotFound, also when it is someone else's.
func (r *Repository) Revoke(ctx context.Context, userID int64, id string) error {
	deleted, err := r.queries(ctx).DeleteSessionOfUser(ctx, db.DeleteSessionOfUserParams{Family: id, UserID: userID})
	if err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	if deleted == 0 {
		return ErrNotFound
	}
	return nil
}

// RevokeOthers ends every session of the user but keep.
func (r *Repository) RevokeOthers(ctx context.Context, userID int64, keep string) error {
	if _, err := r.queries(ctx).DeleteOtherSessionsOfUser(ctx, db.DeleteOtherSessionsOfUserParams{UserID: userID, Family: keep}); err != nil {
		return fmt.Errorf("revoke the other sessions of user %d: %w", userID, err)
	}
	return nil
}

// DeleteExpired removes the tokens whose time has passed and returns how
// many there were. Expired tokens are already refused; this keeps the table
// from growing forever.
func (r *Repository) DeleteExpired(ctx context.Context) (int64, error) {
	deleted, err := r.queries(ctx).DeleteExpiredRefreshTokens(ctx)
	if err != nil {
		return 0, fmt.Errorf("delete expired refresh tokens: %w", err)
	}
	return deleted, nil
}
