package org

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/api"
	"github.com/imlargo/medusa/auth"
)

// PathParam is the path parameter that names the organization a request
// acts in, on every route behind Handler.Enter.
const PathParam = "organization_id"

// Handler serves the organizations of the signed-in user.
type Handler struct {
	service *Service
}

// NewHandler serves organizations from service.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// Enter lets the caller into the organization the path names, for
// auth.Enrich: the principal leaves with that organization as its tenant
// and with the scopes of the caller's role in it. It reads the membership
// on every request, so a member who was removed is out at the next one.
// Anyone who is not a member gets ErrNotFound, whether the organization
// exists or not.
func (h *Handler) Enter(c *medusa.Context, p auth.Principal) (auth.Principal, error) {
	id, err := strconv.ParseInt(c.Param(PathParam), 10, 64)
	if err != nil {
		return auth.Principal{}, ErrNotFound.WithCause(err)
	}
	userID, err := strconv.ParseInt(p.Subject, 10, 64)
	if err != nil || p.Kind != auth.KindUser {
		// A membership is a user's: a service has none.
		return auth.Principal{}, ErrNotFound
	}

	role, err := h.service.RoleOf(c.Ctx(), id, userID)
	if err != nil {
		return auth.Principal{}, err
	}

	// Entered reads this and not the principal: a tenant can also come from
	// a token or from a job, with no membership behind it.
	c.Request = c.Request.WithContext(context.WithValue(c.Ctx(), enteredKey{}, entry{organization: id, user: userID}))

	p.Tenant = strconv.FormatInt(id, 10)
	// What a role allows comes from the membership alone: a token that
	// carries one of these scopes would have it in every organization.
	scopes := slices.DeleteFunc(slices.Clone(p.Scopes), func(scope string) bool { return slices.Contains(roleScopes, scope) })
	p.Scopes = append(scopes, role.Scopes()...)
	return p, nil
}

// entry is what Enter leaves in the context of a request it let in.
type entry struct {
	organization, user int64
}

type enteredKey struct{}

// errNotEntered is a route that reads the organization of the request and
// is not registered behind Enter. It answers 500: the route is wired wrong.
var errNotEntered = errors.New("org: the route is not behind Handler.Enter")

// Entered returns the organization the request acts in and its caller, as
// Enter checked them. Handlers, of this feature and of every feature with data
// of an organization, read the organization from here and never from their
// input: this one was checked against the caller's memberships. On a route
// that is not behind Enter it returns an error that answers 500.
func Entered(ctx context.Context) (id, userID int64, err error) {
	let, ok := ctx.Value(enteredKey{}).(entry)
	if !ok {
		return 0, 0, errNotEntered
	}
	return let.organization, let.user, nil
}

// CreateInput is the body of POST /organizations.
type CreateInput struct {
	Body struct {
		Name string `json:"name" minLength:"1" maxLength:"80" doc:"The name of the organization, as its members see it"`
	}
}

// Create starts an organization the signed-in user owns.
func (h *Handler) Create(ctx context.Context, in *CreateInput) (*Organization, error) {
	userID, ok := auth.SubjectFrom[int64](ctx)
	if !ok {
		return nil, medusa.ErrMissingCredentials
	}
	return h.service.Create(ctx, userID, in.Body.Name)
}

// ListInput pages the organizations of the signed-in user.
type ListInput struct {
	api.Page
}

// List returns the organizations the signed-in user belongs to, with the
// role in each: what a client offers to switch between.
func (h *Handler) List(ctx context.Context, in *ListInput) (*api.List[Organization], error) {
	userID, ok := auth.SubjectFrom[int64](ctx)
	if !ok {
		return nil, medusa.ErrMissingCredentials
	}

	var after int64
	if _, err := api.DecodeCursor(in.Cursor, &after); err != nil {
		return nil, err
	}
	organizations, err := h.service.List(ctx, userID, after, in.Limit+1)
	if err != nil {
		return nil, err
	}
	return api.NewList(organizations, in.Limit, func(last Organization) any { return last.ID }), nil
}

// OrganizationInput names the organization of the request.
type OrganizationInput struct {
	OrganizationID int64 `path:"organization_id" minimum:"1" doc:"The ID of the organization"`
}

// Get returns the organization of the request.
func (h *Handler) Get(ctx context.Context, _ *OrganizationInput) (*Organization, error) {
	id, userID, err := Entered(ctx)
	if err != nil {
		return nil, err
	}
	return h.service.Get(ctx, id, userID)
}

// RenameInput is the body of PATCH /organizations/{organization_id}.
type RenameInput struct {
	OrganizationInput
	Body struct {
		Name string `json:"name" minLength:"1" maxLength:"80" doc:"The new name of the organization"`
	}
}

// Rename gives the organization of the request another name.
func (h *Handler) Rename(ctx context.Context, in *RenameInput) (*Organization, error) {
	id, userID, err := Entered(ctx)
	if err != nil {
		return nil, err
	}
	return h.service.Rename(ctx, id, userID, in.Body.Name)
}

// Delete removes the organization of the request.
func (h *Handler) Delete(ctx context.Context, _ *OrganizationInput) (*api.Empty, error) {
	id, _, err := Entered(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.service.Delete(ctx, id)
}

// MembersInput pages the members of the organization of the request.
type MembersInput struct {
	OrganizationInput
	api.Page
}

// Members lists who belongs to the organization of the request.
func (h *Handler) Members(ctx context.Context, in *MembersInput) (*api.List[Member], error) {
	id, _, err := Entered(ctx)
	if err != nil {
		return nil, err
	}

	var after int64
	if _, err := api.DecodeCursor(in.Cursor, &after); err != nil {
		return nil, err
	}
	members, err := h.service.Members(ctx, id, after, in.Limit+1)
	if err != nil {
		return nil, err
	}
	return api.NewList(members, in.Limit, func(last Member) any { return last.UserID }), nil
}

// MemberInput names a member of the organization of the request.
type MemberInput struct {
	OrganizationInput
	UserID int64 `path:"user_id" minimum:"1" doc:"The ID of the member's user"`
}

// SetRoleInput is the body of PATCH
// /organizations/{organization_id}/members/{user_id}.
type SetRoleInput struct {
	MemberInput
	Body struct {
		Role Role `json:"role" enum:"owner,admin,member" doc:"What the member becomes"`
	}
}

// SetRole changes what a member is in the organization of the request.
func (h *Handler) SetRole(ctx context.Context, in *SetRoleInput) (*Member, error) {
	id, actorID, err := Entered(ctx)
	if err != nil {
		return nil, err
	}
	return h.service.SetRole(ctx, id, actorID, in.UserID, in.Body.Role)
}

// RemoveMember ends the membership of a user in the organization of the
// request.
func (h *Handler) RemoveMember(ctx context.Context, in *MemberInput) (*api.Empty, error) {
	id, actorID, err := Entered(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.service.RemoveMember(ctx, id, actorID, in.UserID)
}

// Leave ends the caller's own membership in the organization of the
// request.
func (h *Handler) Leave(ctx context.Context, _ *OrganizationInput) (*api.Empty, error) {
	id, userID, err := Entered(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.service.Leave(ctx, id, userID)
}

// InviteInput is the body of POST /organizations/{organization_id}/invitations.
type InviteInput struct {
	OrganizationInput
	Body struct {
		Email string `json:"email" format:"email" maxLength:"254" doc:"The address to invite, which needs no account yet"`
		Role  Role   `json:"role" enum:"owner,admin,member" doc:"What the address becomes when it accepts"`
	}
}

// Invite asks an address to join the organization of the request, and
// mails it the link.
func (h *Handler) Invite(ctx context.Context, in *InviteInput) (*Invitation, error) {
	id, actorID, err := Entered(ctx)
	if err != nil {
		return nil, err
	}
	return h.service.Invite(ctx, id, actorID, in.Body.Email, in.Body.Role)
}

// InvitationsInput pages the invitations of the organization of the
// request.
type InvitationsInput struct {
	OrganizationInput
	api.Page
}

// Invitations lists the invitations of the organization of the request
// that wait for an answer.
func (h *Handler) Invitations(ctx context.Context, in *InvitationsInput) (*api.List[Invitation], error) {
	id, _, err := Entered(ctx)
	if err != nil {
		return nil, err
	}

	var after int64
	if _, err := api.DecodeCursor(in.Cursor, &after); err != nil {
		return nil, err
	}
	invitations, err := h.service.Invitations(ctx, id, after, in.Limit+1)
	if err != nil {
		return nil, err
	}
	return api.NewList(invitations, in.Limit, func(last Invitation) any { return last.ID }), nil
}

// InvitationInput names an invitation of the organization of the request.
type InvitationInput struct {
	OrganizationInput
	InvitationID int64 `path:"invitation_id" minimum:"1" doc:"The ID of the invitation"`
}

// Revoke withdraws an invitation of the organization of the request.
func (h *Handler) Revoke(ctx context.Context, in *InvitationInput) (*api.Empty, error) {
	id, _, err := Entered(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.service.Revoke(ctx, id, in.InvitationID)
}

// AnswerInput is the body of the routes that answer an invitation.
type AnswerInput struct {
	Body struct {
		Token string `json:"token" minLength:"1" maxLength:"128" doc:"The token of the link mailed with the invitation"`
	}
}

// Accept makes the signed-in user a member of the organization that
// invited their address.
func (h *Handler) Accept(ctx context.Context, in *AnswerInput) (*Organization, error) {
	userID, ok := auth.SubjectFrom[int64](ctx)
	if !ok {
		return nil, medusa.ErrMissingCredentials
	}
	return h.service.Accept(ctx, userID, in.Body.Token)
}

// Decline answers an invitation with a no. It needs no account.
func (h *Handler) Decline(ctx context.Context, in *AnswerInput) (*api.Empty, error) {
	return nil, h.service.Decline(ctx, in.Body.Token)
}
