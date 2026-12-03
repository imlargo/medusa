package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/imlargo/medusa/postgres"

	"github.com/imlargo/medusa/app/internal/identity/internal/db"
)

// userProviderConstraint is the constraint that gives a user one account
// per provider. The other unique one is the primary key.
const userProviderConstraint = "identities_user_provider"

// Repository stores identities.
type Repository struct {
	pool postgres.Conn
}

// NewRepository stores identities in the database behind pool.
func NewRepository(pool postgres.Conn) *Repository {
	return &Repository{pool: pool}
}

// queries runs on the transaction ctx carries, or on the pool.
func (r *Repository) queries(ctx context.Context) *db.Queries {
	return db.New(postgres.ConnFrom(ctx, r.pool))
}

// Create links the account subject of provider to the user. An account
// that is already linked, to this user or to another, is ErrLinked; a user
// who already has an account of the provider is ErrProviderLinked.
func (r *Repository) Create(ctx context.Context, link Identity) (*Identity, error) {
	row, err := r.queries(ctx).CreateIdentity(ctx, db.CreateIdentityParams{
		Provider: link.Provider,
		Subject:  link.Subject,
		UserID:   link.UserID,
		Email:    link.Email,
	})
	if err != nil {
		return nil, classify("create identity", err)
	}
	return toIdentity(row), nil
}

// Get returns the identity of the account subject of provider, or
// ErrNotFound.
func (r *Repository) Get(ctx context.Context, provider, subject string) (*Identity, error) {
	row, err := r.queries(ctx).GetIdentity(ctx, db.GetIdentityParams{Provider: provider, Subject: subject})
	if err != nil {
		return nil, classify("get identity", err)
	}
	return toIdentity(row), nil
}

// DeleteOfUser removes every link to the user: no provider account signs
// in to it until one is linked again.
func (r *Repository) DeleteOfUser(ctx context.Context, userID int64) error {
	if err := r.queries(ctx).DeleteUserIdentities(ctx, userID); err != nil {
		return classify("delete the identities of a user", err)
	}
	return nil
}

func toIdentity(row db.Identity) *Identity {
	return &Identity{
		Provider:  row.Provider,
		Subject:   row.Subject,
		UserID:    row.UserID,
		Email:     row.Email,
		CreatedAt: row.CreatedAt.Time,
	}
}

// classify maps the driver errors callers act on to this package's errors,
// and wraps everything else with the operation that failed.
func classify(op string, err error) error {
	if postgres.IsNoRows(err) {
		return ErrNotFound.WithCause(fmt.Errorf("%s: %w", op, err))
	}
	if postgres.IsUniqueViolation(err) {
		var violation *pgconn.PgError
		if errors.As(err, &violation) && violation.ConstraintName == userProviderConstraint {
			return ErrProviderLinked.WithCause(fmt.Errorf("%s: %w", op, err))
		}
		return ErrLinked.WithCause(fmt.Errorf("%s: %w", op, err))
	}
	return fmt.Errorf("%s: %w", op, err)
}
