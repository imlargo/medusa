package org

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/auth"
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
		return 0, fmt.Errorf("create organization: %w", err)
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
	rows, err := r.queries(ctx).ListOrganizationsOfUser(ctx, db.ListOrganizationsOfUserParams{UserID: userID, After: after, PageSize: int64(limit)})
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

// Delete removes the organization, and by the cascade its memberships and
// what is left of its invitations.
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
	if postgres.IsUniqueViolation(err) {
		return ErrAlreadyMember.WithCause(fmt.Errorf("add member: %w", err))
	}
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
	rows, err := r.queries(ctx).ListMembers(ctx, db.ListMembersParams{OrganizationID: id, After: after, PageSize: int64(limit)})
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

// Invite stores an invitation of email to the organization, in the place
// of the one the address had there.
func (r *Repository) Invite(ctx context.Context, id int64, email string, role Role, invitedBy int64, expiresAt time.Time) (*Invitation, error) {
	if !role.Valid() {
		return nil, fmt.Errorf("invite: %q is not a role", role)
	}
	row, err := r.queries(ctx).UpsertInvitation(ctx, db.UpsertInvitationParams{
		OrganizationID: id,
		Email:          email,
		Role:           string(role),
		InvitedBy:      pgtype.Int8{Int64: invitedBy, Valid: true},
		ExpiresAt:      pgtype.Timestamptz{Time: expiresAt, Valid: true},
	})
	if err != nil {
		return nil, classify("invite", err, ErrNotFound)
	}
	return toInvitation(row.ID, row.OrganizationID, row.Email, row.Role, row.InvitedBy, row.ExpiresAt, row.CreatedAt), nil
}

// Invitation returns the invitation with the ID, of whichever
// organization: the ID comes from the token of its link or from the job
// that mails it, never from a request.
func (r *Repository) Invitation(ctx context.Context, invitationID int64) (*Invitation, error) {
	row, err := r.queries(ctx).GetInvitation(ctx, invitationID)
	if err != nil {
		return nil, classify("get invitation", err, ErrInvitationNotFound)
	}
	return toInvitation(row.ID, row.OrganizationID, row.Email, row.Role, row.InvitedBy, row.ExpiresAt, row.CreatedAt), nil
}

// Invitations returns up to limit invitations of the organization that
// still wait, by ID, starting after the one with the ID after.
func (r *Repository) Invitations(ctx context.Context, id, after int64, limit int) ([]Invitation, error) {
	rows, err := r.queries(ctx).ListInvitations(ctx, db.ListInvitationsParams{OrganizationID: id, After: after, PageSize: int64(limit)})
	if err != nil {
		return nil, classify("list invitations", err, ErrInvitationNotFound)
	}

	invitations := make([]Invitation, len(rows))
	for i, row := range rows {
		invitations[i] = *toInvitation(row.ID, row.OrganizationID, row.Email, row.Role, row.InvitedBy, row.ExpiresAt, row.CreatedAt)
	}
	return invitations, nil
}

// CountOtherInvitations returns how many invitations of the organization
// wait for an address other than email.
func (r *Repository) CountOtherInvitations(ctx context.Context, id int64, email string) (int64, error) {
	count, err := r.queries(ctx).CountOtherInvitations(ctx, db.CountOtherInvitationsParams{OrganizationID: id, Email: email})
	if err != nil {
		return 0, classify("count invitations", err, ErrInvitationNotFound)
	}
	return count, nil
}

// RevokeInvitation removes an invitation of the organization. It is
// ErrInvitationNotFound for one of another organization.
func (r *Repository) RevokeInvitation(ctx context.Context, id, invitationID int64) error {
	revoked, err := r.queries(ctx).RevokeInvitation(ctx, db.RevokeInvitationParams{OrganizationID: id, ID: invitationID})
	if err != nil {
		return classify("revoke invitation", err, ErrInvitationNotFound)
	}
	if revoked == 0 {
		return ErrInvitationNotFound
	}
	return nil
}

// DeleteInvitation removes the invitation its link answered.
func (r *Repository) DeleteInvitation(ctx context.Context, invitationID int64) error {
	if _, err := r.queries(ctx).DeleteInvitation(ctx, invitationID); err != nil {
		return classify("delete invitation", err, ErrInvitationNotFound)
	}
	return nil
}

// DeleteInvitations removes every invitation of the organization.
func (r *Repository) DeleteInvitations(ctx context.Context, id int64) error {
	if err := r.queries(ctx).DeleteInvitationsOfOrganization(ctx, id); err != nil {
		return classify("delete the invitations of an organization", err, ErrInvitationNotFound)
	}
	return nil
}

// DeleteExpiredInvitations removes the invitations nobody answered in
// time, and returns how many.
func (r *Repository) DeleteExpiredInvitations(ctx context.Context) (int64, error) {
	deleted, err := r.queries(ctx).DeleteExpiredInvitations(ctx)
	if err != nil {
		return 0, classify("delete expired invitations", err, ErrInvitationNotFound)
	}
	return deleted, nil
}

// IsMemberByEmail reports whether the user with the address belongs to the
// organization.
func (r *Repository) IsMemberByEmail(ctx context.Context, id int64, email string) (bool, error) {
	member, err := r.queries(ctx).IsMemberByEmail(ctx, db.IsMemberByEmailParams{OrganizationID: id, Email: email})
	if err != nil {
		return false, classify("find a member by email", err, ErrMemberNotFound)
	}
	return member, nil
}

// Name returns the name of the organization.
func (r *Repository) Name(ctx context.Context, id int64) (string, error) {
	name, err := r.queries(ctx).GetOrganizationName(ctx, id)
	if err != nil {
		return "", classify("get the name of an organization", err, ErrNotFound)
	}
	return name, nil
}

// AddressOf returns the address of a user and whether the user verified
// it. It is ErrMemberNotFound when there is no such user.
func (r *Repository) AddressOf(ctx context.Context, userID int64) (email string, verified bool, err error) {
	row, err := r.queries(ctx).GetUserAddress(ctx, userID)
	if err != nil {
		return "", false, classify("get the address of a user", err, ErrMemberNotFound)
	}
	return row.Email, row.EmailVerifiedAt.Valid, nil
}

// invitationTokens is the auth.OneTimeTokenStore of the links of
// invitations: a token's subject is the ID of its invitation, and its hash
// a column of that row. An invitation has one link at a time.
type invitationTokens struct {
	r *Repository
}

var _ auth.OneTimeTokenStore = invitationTokens{}

// Replace stores token as the link of its invitation, in the place of the
// one before. It is ErrInvitationNotFound for an invitation that is gone:
// nothing was stored, and a link mailed with the token would open nothing.
func (s invitationTokens) Replace(ctx context.Context, token auth.OneTimeToken) error {
	invitationID, err := strconv.ParseInt(token.Subject, 10, 64)
	if err != nil {
		return fmt.Errorf("replace invitation token: subject %q is not an invitation ID", token.Subject)
	}
	stored, err := s.r.queries(ctx).SetInvitationToken(ctx, db.SetInvitationTokenParams{
		ID:             invitationID,
		TokenHash:      pgtype.Text{String: token.Hash, Valid: true},
		TokenExpiresAt: pgtype.Timestamptz{Time: token.ExpiresAt, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("replace invitation token: %w", err)
	}
	if stored == 0 {
		return ErrInvitationNotFound
	}
	return nil
}

// Take removes the token with hash from its invitation and returns it. An
// unknown hash is auth.ErrOneTimeTokenNotFound.
func (s invitationTokens) Take(ctx context.Context, hash string) (auth.OneTimeToken, error) {
	row, err := s.r.queries(ctx).TakeInvitationToken(ctx, pgtype.Text{String: hash, Valid: true})
	if postgres.IsNoRows(err) {
		return auth.OneTimeToken{}, auth.ErrOneTimeTokenNotFound
	}
	if err != nil {
		return auth.OneTimeToken{}, fmt.Errorf("take invitation token: %w", err)
	}
	return auth.OneTimeToken{
		Hash:      hash,
		Purpose:   purposeInvitation,
		Subject:   strconv.FormatInt(row.ID, 10),
		ExpiresAt: row.TokenExpiresAt.Time,
	}, nil
}

func toInvitation(id, organizationID int64, email, role string, invitedBy pgtype.Int8, expiresAt, createdAt pgtype.Timestamptz) *Invitation {
	invitation := &Invitation{
		ID:             id,
		OrganizationID: organizationID,
		Email:          email,
		Role:           Role(role),
		ExpiresAt:      expiresAt.Time,
		CreatedAt:      createdAt.Time,
	}
	if invitedBy.Valid {
		invitation.InvitedBy = &invitedBy.Int64
	}
	return invitation
}

// classify maps a missing row to what it means to op, notFound, and wraps
// everything else with the operation that failed.
func classify(op string, err error, notFound *apperr.Error) error {
	if postgres.IsNoRows(err) {
		return notFound.WithCause(fmt.Errorf("%s: %w", op, err))
	}
	return fmt.Errorf("%s: %w", op, err)
}
