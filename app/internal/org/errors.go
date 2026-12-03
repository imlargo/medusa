package org

import "github.com/imlargo/medusa/apperr"

var (
	// ErrNotFound: there is no such organization, or the caller is not a
	// member of it. One answer for both, so the ID of an organization says
	// nothing to someone outside it.
	ErrNotFound = apperr.NotFound("org.not_found", "the organization does not exist, or you are not a member of it")

	// ErrMemberNotFound: the user is not a member of the organization.
	ErrMemberNotFound = apperr.NotFound("org.member_not_found", "this user is not a member of the organization")

	// ErrAlreadyMember: the user already belongs to the organization.
	ErrAlreadyMember = apperr.Conflict("org.already_member", "this user is already a member of the organization")

	// ErrLastOwner: the change would leave the organization without an
	// owner.
	ErrLastOwner = apperr.FailedPrecondition("org.last_owner", "the organization needs an owner: make another member an owner first, or delete the organization")

	// ErrRoleNotAllowed: the caller's role does not reach the member or the
	// role the change is about.
	ErrRoleNotAllowed = apperr.PermissionDenied("org.role_not_allowed", "your role in the organization does not allow this change")

	// ErrNameRequired: the name is empty once the space around it is gone.
	ErrNameRequired = apperr.Invalid("org.name_required", "the organization needs a name")

	// ErrNameTooLong: the name has more than MaxNameLength characters. The
	// routes refuse such a name before the service sees it, as any field
	// that is too long: this is what a caller of the Go API gets.
	ErrNameTooLong = apperr.Invalid("org.name_too_long", "the name of the organization is too long: 80 characters at most")
)
