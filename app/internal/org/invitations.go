package org

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/imlargo/medusa/auth"

	"github.com/imlargo/medusa/app/internal/user"
)

const (
	// InvitationTTL is how long an invitation waits for an answer, and how
	// long the link of its mail works.
	InvitationTTL = 7 * 24 * time.Hour

	// MaxInvitations is how many invitations of one organization may wait
	// at once: each one is a mail to an address that did not ask for it.
	MaxInvitations = 100

	// purposeInvitation is the purpose of the token of an invitation's
	// link.
	purposeInvitation = "org.invitation"
)

// Invitation asks an address to join an organization with a role. It waits
// until it is accepted, declined or revoked, or until it expires.
type Invitation struct {
	ID             int64 `json:"id"`
	OrganizationID int64 `json:"organization_id"`

	// Email is the address invited, which may have no account yet.
	Email string `json:"email"`
	Role  Role   `json:"role" enum:"owner,admin,member"`

	// InvitedBy is the user who sent it. nil once that user is gone.
	InvitedBy *int64 `json:"invited_by"`

	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// InvitationLink is what the mail of an invitation says: the invitation,
// the name of its organization and the token of its link.
type InvitationLink struct {
	Invitation
	Organization string
	Token        string
}

// Invite asks email to join the organization as role, on behalf of the
// member actorID, and enqueues the mail. An address that was already
// invited gets a new invitation and a new link: the one before stops
// working. It is ErrRoleNotAllowed for a role above the actor's own,
// ErrAlreadyMember for the address of a member, and ErrTooManyInvitations
// once MaxInvitations wait.
func (s *Service) Invite(ctx context.Context, id, actorID int64, email string, role Role) (*Invitation, error) {
	email = user.NormalizeEmail(email)

	var invited *Invitation
	err := s.changeMembers(ctx, id, func(ctx context.Context) error {
		// The role is given as it would be to a member: nobody invites
		// above their own.
		if err := s.reach(ctx, id, actorID, role, role); err != nil {
			return err
		}
		member, err := s.orgs.IsMemberByEmail(ctx, id, email)
		if err != nil {
			return err
		}
		if member {
			return ErrAlreadyMember
		}
		// Inviting an address again takes no new place.
		waiting, err := s.orgs.CountOtherInvitations(ctx, id, email)
		if err != nil {
			return err
		}
		if waiting >= MaxInvitations {
			return ErrTooManyInvitations
		}

		invited, err = s.orgs.Invite(ctx, id, email, role, actorID, time.Now().Add(InvitationTTL))
		if err != nil {
			return err
		}
		return s.store.Enqueue(ctx, KindInvitation, InvitationJob{InvitationID: invited.ID})
	})
	return invited, err
}

// Invitations returns up to limit invitations of the organization that
// wait, by ID, starting after the one with the ID after.
func (s *Service) Invitations(ctx context.Context, id, after int64, limit int) ([]Invitation, error) {
	return s.orgs.Invitations(ctx, id, after, limit)
}

// Revoke withdraws an invitation of the organization: its link stops
// working. It is ErrInvitationNotFound for one that is not waiting there.
func (s *Service) Revoke(ctx context.Context, id, invitationID int64) error {
	return s.orgs.RevokeInvitation(ctx, id, invitationID)
}

// IssueInvitation makes the link of an invitation, for the job that mails
// it. A link made before stops working. It is ErrInvitationNotFound for an
// invitation that was answered, revoked or has expired.
func (s *Service) IssueInvitation(ctx context.Context, invitationID int64) (*InvitationLink, error) {
	var link *InvitationLink
	err := s.store.WithTx(ctx, func(ctx context.Context) error {
		invitation, err := s.orgs.Invitation(ctx, invitationID)
		if err != nil {
			return err
		}
		if !time.Now().Before(invitation.ExpiresAt) {
			return ErrInvitationNotFound
		}
		name, err := s.orgs.Name(ctx, invitation.OrganizationID)
		if err != nil {
			return err
		}
		token, err := s.invitations.Issue(ctx, strconv.FormatInt(invitation.ID, 10))
		if err != nil {
			return err
		}
		link = &InvitationLink{Invitation: *invitation, Organization: name, Token: token}
		return nil
	})
	return link, err
}

// Accept makes the user a member of the organization that invited their
// address, with the token of the link mailed to it, and returns the
// organization as they now see it. The token is
// auth.ErrInvalidOneTimeToken when it is unknown, used, revoked or
// expired. An account with another address is
// ErrInvitationForAnotherAddress, and one that has not verified the
// address is ErrAddressNotVerified. The link keeps working after both.
//
// The link alone does not prove who holds it: mail is forwarded. The
// membership is for whoever proved the mailbox to the account, and
// registering an address proves nothing, so an account made with the
// invited address by someone who only has the link joins nothing.
func (s *Service) Accept(ctx context.Context, userID int64, token string) (*Organization, error) {
	var joined *Organization
	err := s.store.WithTx(ctx, func(ctx context.Context) error {
		invitation, err := s.answered(ctx, token)
		if err != nil {
			return err
		}
		email, verified, err := s.orgs.AddressOf(ctx, userID)
		if err != nil && !errors.Is(err, ErrMemberNotFound) {
			return err
		}
		if email != invitation.Email {
			return ErrInvitationForAnotherAddress
		}
		if !verified {
			return ErrAddressNotVerified
		}

		// No lock of the organization: a new member takes no owner away, and
		// an address has one invitation, whose token this transaction
		// holds. Service.Delete removes the invitations before the
		// organization for this: it then waits here for the invitation and
		// not for the organization, which the new membership references.
		// A member already, by another way: the invitation is answered and
		// the role stays what it is.
		_, err = s.orgs.Role(ctx, invitation.OrganizationID, userID)
		switch {
		case errors.Is(err, ErrMemberNotFound):
			if err := s.orgs.AddMember(ctx, invitation.OrganizationID, userID, invitation.Role); err != nil {
				return err
			}
			err = s.store.Publish(ctx, EventInvitationAccepted, InvitationAccepted{
				OrganizationID: invitation.OrganizationID,
				UserID:         userID,
				Role:           invitation.Role,
				InvitedBy:      invitation.InvitedBy,
			})
			if err != nil {
				return err
			}
		case err != nil:
			return err
		}

		joined, err = s.orgs.Get(ctx, invitation.OrganizationID, userID)
		return err
	})
	return joined, err
}

// Decline answers an invitation with a no, with the token of its link. It
// needs no account: the token is the credential.
func (s *Service) Decline(ctx context.Context, token string) error {
	return s.store.WithTx(ctx, func(ctx context.Context) error {
		_, err := s.answered(ctx, token)
		return err
	})
}

// answered redeems the token of an invitation's link and removes the
// invitation, which it returns. Call it in the transaction of the answer:
// a refusal later in it leaves the invitation and its link as they were.
func (s *Service) answered(ctx context.Context, token string) (*Invitation, error) {
	subject, err := s.invitations.Redeem(ctx, token)
	if err != nil {
		return nil, err
	}
	invitationID, err := strconv.ParseInt(subject, 10, 64)
	if err != nil {
		return nil, auth.ErrInvalidOneTimeToken.WithCause(err)
	}

	invitation, err := s.orgs.Invitation(ctx, invitationID)
	if errors.Is(err, ErrInvitationNotFound) {
		return nil, auth.ErrInvalidOneTimeToken.WithCause(err)
	}
	if err != nil {
		return nil, err
	}
	if !time.Now().Before(invitation.ExpiresAt) {
		return nil, auth.ErrInvalidOneTimeToken
	}
	if err := s.orgs.DeleteInvitation(ctx, invitationID); err != nil {
		return nil, err
	}
	return invitation, nil
}

// PurgeInvitations removes the invitations nobody answered in time, and
// returns how many.
func (s *Service) PurgeInvitations(ctx context.Context) (int64, error) {
	return s.orgs.DeleteExpiredInvitations(ctx)
}
