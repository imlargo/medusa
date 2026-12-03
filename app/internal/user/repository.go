package user

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/imlargo/medusa/postgres"

	"github.com/imlargo/medusa/app/internal/user/internal/db"
)

// Repository stores accounts. It speaks the package's errors: a missing row
// is ErrNotFound and a duplicate email ErrEmailTaken, so no driver error
// reaches the callers.
type Repository struct {
	pool postgres.Conn
}

// NewRepository stores accounts in the database behind pool.
func NewRepository(pool postgres.Conn) *Repository {
	return &Repository{pool: pool}
}

// queries runs on the transaction ctx carries, or on the pool.
func (r *Repository) queries(ctx context.Context) *db.Queries {
	return db.New(postgres.ConnFrom(ctx, r.pool))
}

// Create stores a new account with an already hashed password.
func (r *Repository) Create(ctx context.Context, email, passwordHash string) (*User, error) {
	row, err := r.queries(ctx).CreateUser(ctx, db.CreateUserParams{Email: NormalizeEmail(email), Password: passwordHash})
	if err != nil {
		return nil, classify("create user", err)
	}
	return toUser(row), nil
}

// CreateVerified stores a new account that has no password and whose
// address is already verified: the one of someone who signed in at an
// identity provider that verified it. It gets a password through a
// password reset.
func (r *Repository) CreateVerified(ctx context.Context, email string) (*User, error) {
	row, err := r.queries(ctx).CreateVerifiedUser(ctx, NormalizeEmail(email))
	if err != nil {
		return nil, classify("create verified user", err)
	}
	return toUser(row), nil
}

// Get returns the account with id.
func (r *Repository) Get(ctx context.Context, id int64) (*User, error) {
	row, err := r.queries(ctx).GetUser(ctx, id)
	if err != nil {
		return nil, classify("get user", err)
	}
	return toUser(row), nil
}

// GetByEmail returns the account with email, in any letter case.
func (r *Repository) GetByEmail(ctx context.Context, email string) (*User, error) {
	row, err := r.queries(ctx).GetUserByEmail(ctx, NormalizeEmail(email))
	if err != nil {
		return nil, classify("get user by email", err)
	}
	return toUser(row), nil
}

// SetPassword replaces the stored hash of the account's password.
func (r *Repository) SetPassword(ctx context.Context, id int64, passwordHash string) error {
	if err := r.queries(ctx).UpdateUserPassword(ctx, db.UpdateUserPasswordParams{ID: id, Password: passwordHash}); err != nil {
		return classify("set user password", err)
	}
	return nil
}

// ReplacePassword sets the hash of the account's password to newHash if it
// is still oldHash, and reports whether it was: a caller who proved to know
// a password replaces that one, not whichever is stored by now.
func (r *Repository) ReplacePassword(ctx context.Context, id int64, oldHash, newHash string) (bool, error) {
	replaced, err := r.queries(ctx).ReplaceUserPassword(ctx, db.ReplaceUserPasswordParams{ID: id, OldPassword: oldHash, NewPassword: newHash})
	if err != nil {
		return false, classify("replace user password", err)
	}
	return replaced == 1, nil
}

// SetPendingEmail records the address the account asked to change to. An
// empty one forgets the change that was waiting. It does not look for
// another account with the address: ApplyPendingEmail is where that is
// decided.
func (r *Repository) SetPendingEmail(ctx context.Context, id int64, email string) error {
	email = NormalizeEmail(email)
	pending := pgtype.Text{String: email, Valid: email != ""}
	if err := r.queries(ctx).SetUserPendingEmail(ctx, db.SetUserPendingEmailParams{ID: id, PendingEmail: pending}); err != nil {
		return classify("set user pending email", err)
	}
	return nil
}

// RequestPendingEmail records the address the account asked to change to,
// if passwordHash is still the stored hash of its password, and reports
// whether it was: a caller who proved to know a password asks with that
// one, not after a reset replaced it and dropped what was waiting.
func (r *Repository) RequestPendingEmail(ctx context.Context, id int64, passwordHash, email string) (bool, error) {
	pending := pgtype.Text{String: NormalizeEmail(email), Valid: true}
	requested, err := r.queries(ctx).RequestUserPendingEmail(ctx, db.RequestUserPendingEmailParams{ID: id, Password: passwordHash, PendingEmail: pending})
	if err != nil {
		return false, classify("request user pending email", err)
	}
	return requested == 1, nil
}

// Settled returns the account with id as it is once every write of it that
// is in progress has finished: it waits for them. For a decision that a
// change being committed right now would make wrong.
func (r *Repository) Settled(ctx context.Context, id int64) (*User, error) {
	row, err := r.queries(ctx).GetSettledUser(ctx, id)
	if err != nil {
		return nil, classify("get settled user", err)
	}
	return toUser(row), nil
}

// ApplyPendingEmail makes email the account's address, verified, if it is
// the one the account is waiting on, and reports whether it was. An address
// another account took meanwhile is ErrEmailTaken.
func (r *Repository) ApplyPendingEmail(ctx context.Context, id int64, email string) (bool, error) {
	applied, err := r.queries(ctx).ApplyUserPendingEmail(ctx, db.ApplyUserPendingEmailParams{ID: id, PendingEmail: NormalizeEmail(email)})
	if err != nil {
		return false, classify("apply user pending email", err)
	}
	return applied == 1, nil
}

// PasswordIs reports whether passwordHash is still the stored hash of the
// account. It waits for a transaction that is replacing the password, so
// the answer is about the password that stays. A session created for a
// caller who proved the old password is checked with it.
func (r *Repository) PasswordIs(ctx context.Context, id int64, passwordHash string) (bool, error) {
	stored, err := r.queries(ctx).LockUserPassword(ctx, id)
	if err != nil {
		return false, classify("read user password", err)
	}
	return stored == passwordHash, nil
}

// MarkEmailVerified records that the owner of the account proved its
// address is theirs. An account already verified keeps its first date.
func (r *Repository) MarkEmailVerified(ctx context.Context, id int64) error {
	if err := r.queries(ctx).MarkUserEmailVerified(ctx, id); err != nil {
		return classify("mark user email verified", err)
	}
	return nil
}

// Delete removes the account with id.
func (r *Repository) Delete(ctx context.Context, id int64) error {
	if err := r.queries(ctx).DeleteUser(ctx, id); err != nil {
		return classify("delete user", err)
	}
	return nil
}

func toUser(row db.User) *User {
	u := &User{
		ID:        row.ID,
		CreatedAt: row.CreatedAt.Time,
		UpdatedAt: row.UpdatedAt.Time,
		Email:     row.Email,
		Password:  row.Password,

		PendingEmail: row.PendingEmail.String,
	}
	if row.EmailVerifiedAt.Valid {
		u.EmailVerifiedAt = &row.EmailVerifiedAt.Time
	}
	return u
}

// classify maps the driver errors callers act on to this package's errors,
// and wraps everything else with the operation that failed.
func classify(op string, err error) error {
	if postgres.IsNoRows(err) {
		return ErrNotFound.WithCause(fmt.Errorf("%s: %w", op, err))
	}
	// The email is the only unique column besides the primary key.
	if postgres.IsUniqueViolation(err) {
		return ErrEmailTaken.WithCause(fmt.Errorf("%s: %w", op, err))
	}
	return fmt.Errorf("%s: %w", op, err)
}
