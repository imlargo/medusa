package org

import (
	"context"
	"fmt"

	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/postgres"

	"github.com/imlargo/medusa/app/internal/org/internal/db"
)

// Repository stores organizations and their memberships.
type Repository struct {
	pool postgres.Conn
}

// NewRepository stores organizations in the database behind pool.
func NewRepository(pool postgres.Conn) *Repository {
	return &Repository{pool: pool}
}

// queries runs on the transaction ctx carries, or on the pool.
func (r *Repository) queries(ctx context.Context) *db.Queries {
	return db.New(postgres.ConnFrom(ctx, r.pool))
}

// Create stores an organization, which has no member yet, and returns its
// ID.
func (r *Repository) Create(ctx context.Context, name string) (int64, error) {
	row, err := r.queries(ctx).CreateOrganization(ctx, name)
	if err != nil {
		return 0, classify("create organization", err, ErrNotFound)
	}
	return row.ID, nil
}

// Get returns the organization as the user, one of its members, sees it. It
// is ErrNotFound for anyone else.
func (r *Repository) Get(ctx context.Context, id, userID int64) (*Organization, error) {
	row, err := r.queries(ctx).GetOrganizationOfUser(ctx, db.GetOrganizationOfUserParams{OrganizationID: id, UserID: userID})
	if err != nil {
		return nil, classify("get organization", err, ErrNotFound)
	}
	return &Organization{ID: row.ID, Name: row.Name, CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time, Role: Role(row.Role)}, nil
}

// ListOfUser returns up to limit organizations the user belongs to, by ID,
// starting after the one with the ID after.
func (r *Repository) ListOfUser(ctx context.Context, userID, after int64, limit int) ([]Organization, error) {
	rows, err := r.queries(ctx).ListOrganizationsOfUser(ctx, db.ListOrganizationsOfUserParams{UserID: userID, After: after, PageSize: int32(limit)})
	if err != nil {
		return nil, classify("list the organizations of a user", err, ErrNotFound)
	}

	organizations := make([]Organization, len(rows))
	for i, row := range rows {
		organizations[i] = Organization{ID: row.ID, Name: row.Name, CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time, Role: Role(row.Role)}
	}
	return organizations, nil
}

// Lock holds the organization until the transaction of ctx ends, so two
// changes to its members take turns. It is ErrNotFound when the
// organization is gone.
func (r *Repository) Lock(ctx context.Context, id int64) error {
	if _, err := r.queries(ctx).LockOrganization(ctx, id); err != nil {
		return classify("lock organization", err, ErrNotFound)
	}
	return nil
}

// Rename gives the organization another name.
func (r *Repository) Rename(ctx context.Context, id int64, name string) error {
	renamed, err := r.queries(ctx).RenameOrganization(ctx, db.RenameOrganizationParams{ID: id, Name: name})
	if err != nil {
		return classify("rename organization", err, ErrNotFound)
	}
	if renamed == 0 {
		return ErrNotFound
	}
	return nil
}

// Delete removes the organization and its memberships.
func (r *Repository) Delete(ctx context.Context, id int64) error {
	deleted, err := r.queries(ctx).DeleteOrganization(ctx, id)
	if err != nil {
		return classify("delete organization", err, ErrNotFound)
	}
	if deleted == 0 {
		return ErrNotFound
	}
	return nil
}

// AddMember makes the user a member of the organization, with role. It is
// ErrAlreadyMember when they are one.
func (r *Repository) AddMember(ctx context.Context, id, userID int64, role Role) error {
	if !role.Valid() {
		return fmt.Errorf("add member: %q is not a role", role)
	}
	err := r.queries(ctx).CreateMembership(ctx, db.CreateMembershipParams{OrganizationID: id, UserID: userID, Role: string(role)})
	if err != nil {
		return classify("add member", err, ErrNotFound)
	}
	return nil
}

// Role returns what the user is in the organization, and
// ErrMemberNotFound when they are not a member.
func (r *Repository) Role(ctx context.Context, id, userID int64) (Role, error) {
	role, err := r.queries(ctx).GetMembershipRole(ctx, db.GetMembershipRoleParams{OrganizationID: id, UserID: userID})
	if err != nil {
		return "", classify("get the role of a member", err, ErrMemberNotFound)
	}
	return Role(role), nil
}

// Member returns the user as a member of the organization.
func (r *Repository) Member(ctx context.Context, id, userID int64) (*Member, error) {
	row, err := r.queries(ctx).GetMember(ctx, db.GetMemberParams{OrganizationID: id, UserID: userID})
	if err != nil {
		return nil, classify("get member", err, ErrMemberNotFound)
	}
	return &Member{UserID: row.UserID, Email: row.Email, Role: Role(row.Role), JoinedAt: row.CreatedAt.Time}, nil
}

// Members returns up to limit members of the organization, by user ID,
// starting after the user with the ID after.
func (r *Repository) Members(ctx context.Context, id, after int64, limit int) ([]Member, error) {
	rows, err := r.queries(ctx).ListMembers(ctx, db.ListMembersParams{OrganizationID: id, After: after, PageSize: int32(limit)})
	if err != nil {
		return nil, classify("list members", err, ErrMemberNotFound)
	}

	members := make([]Member, len(rows))
	for i, row := range rows {
		members[i] = Member{UserID: row.UserID, Email: row.Email, Role: Role(row.Role), JoinedAt: row.CreatedAt.Time}
	}
	return members, nil
}

// SetRole changes what a member is in the organization.
func (r *Repository) SetRole(ctx context.Context, id, userID int64, role Role) error {
	if !role.Valid() {
		return fmt.Errorf("set the role of a member: %q is not a role", role)
	}
	changed, err := r.queries(ctx).SetMembershipRole(ctx, db.SetMembershipRoleParams{OrganizationID: id, UserID: userID, Role: string(role)})
	if err != nil {
		return classify("set the role of a member", err, ErrMemberNotFound)
	}
	if changed == 0 {
		return ErrMemberNotFound
	}
	return nil
}

// RemoveMember ends the user's membership.
func (r *Repository) RemoveMember(ctx context.Context, id, userID int64) error {
	removed, err := r.queries(ctx).DeleteMembership(ctx, db.DeleteMembershipParams{OrganizationID: id, UserID: userID})
	if err != nil {
		return classify("remove member", err, ErrMemberNotFound)
	}
	if removed == 0 {
		return ErrMemberNotFound
	}
	return nil
}

// CountWithRole returns how many members of the organization have role.
func (r *Repository) CountWithRole(ctx context.Context, id int64, role Role) (int64, error) {
	count, err := r.queries(ctx).CountMembersWithRole(ctx, db.CountMembersWithRoleParams{OrganizationID: id, Role: string(role)})
	if err != nil {
		return 0, classify("count members", err, ErrMemberNotFound)
	}
	return count, nil
}

// classify maps the driver errors callers act on to this package's errors,
// and wraps everything else with the operation that failed. notFound is
// what a missing row means to op.
func classify(op string, err error, notFound *apperr.Error) error {
	if postgres.IsNoRows(err) {
		return notFound.WithCause(fmt.Errorf("%s: %w", op, err))
	}
	if postgres.IsUniqueViolation(err) {
		return ErrAlreadyMember.WithCause(fmt.Errorf("%s: %w", op, err))
	}
	return fmt.Errorf("%s: %w", op, err)
}
