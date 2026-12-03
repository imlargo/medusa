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

	// ErrInvitationNotFound: the organization has no such invitation
	// waiting.
	ErrInvitationNotFound = apperr.NotFound("org.invitation_not_found", "this invitation does not exist, or was already answered")

	// ErrInvitationForAnotherAddress: the invitation was sent to an address
	// that is not the one of the account that follows its link.
	ErrInvitationForAnotherAddress = apperr.PermissionDenied("org.invitation_for_another_address", "this invitation was sent to another email address: sign in with the account of that address")

	// ErrAddressNotVerified: the account that follows the link of an
	// invitation has the invited address and has not proved that the
	// mailbox is its own.
	ErrAddressNotVerified = apperr.PermissionDenied("org.address_not_verified", "verify your email address before accepting the invitation")

	// ErrTooManyInvitations: the organization has as many invitations
	// waiting as it may.
	ErrTooManyInvitations = apperr.ResourceExhausted("org.too_many_invitations", "the organization has too many invitations waiting: revoke some, or wait for them to be answered")
)
