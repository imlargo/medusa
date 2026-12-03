package org

import (
	"context"
	"errors"
	"time"

	"github.com/imlargo/medusa/mail"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/mails"
)

// EventInvitationAccepted is published when an invited address joins its
// organization.
const EventInvitationAccepted = "org.invitation_accepted"

// InvitationAccepted is the data of EventInvitationAccepted.
type InvitationAccepted struct {
	OrganizationID int64 `json:"organization_id"`
	// UserID is the new member.
	UserID int64 `json:"user_id"`
	Role   Role  `json:"role"`
	// InvitedBy is the user who sent the invitation. nil once that user is
	// gone.
	InvitedBy *int64 `json:"invited_by,omitempty"`
}

// KindInvitation mails the link of an invitation.
var KindInvitation = queue.Kind[InvitationJob]{Name: "org.invitation", Timeout: time.Minute, Concurrency: mails.Concurrency}

// InvitationJob is the payload of KindInvitation.
type InvitationJob struct {
	InvitationID int64 `json:"invitation_id"`
}

// KindPurgeInvitations runs daily and deletes the invitations nobody
// answered in time.
var KindPurgeInvitations = queue.Kind[struct{}]{Name: "org.purge_invitations", Timeout: 5 * time.Minute}

// SendInvitation handles KindInvitation jobs: it mails a new link to the
// invited address, and does nothing for an invitation that was answered,
// revoked or has expired. A run that is repeated mails a new link and
// voids the one before. answerURL is the page of the frontend that takes
// the token.
func SendInvitation(service *Service, sender mail.Sender, templates *mail.Templates, answerURL string) func(ctx context.Context, job InvitationJob) error {
	return func(ctx context.Context, job InvitationJob) error {
		link, err := service.IssueInvitation(ctx, job.InvitationID)
		if errors.Is(err, ErrInvitationNotFound) || errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}

		msg, err := mails.Invitation.Render(templates, mails.InvitationData{
			Organization: link.Organization,
			Role:         string(link.Role),
			// In the fragment, like the link of a reset.
			Link: answerURL + "#token=" + link.Token,
			Days: int(InvitationTTL.Hours() / 24),
		})
		if err != nil {
			// The template was rendered with its sample when it was loaded,
			// so this is data it cannot take: the same on every attempt.
			return queue.Permanent(err)
		}
		msg.To = []string{link.Email}

		err = sender.Send(ctx, msg)
		if mail.IsPermanent(err) {
			// The address does not exist: the same send fails the same way.
			return queue.Permanent(err)
		}
		return err
	}
}

// PurgeInvitations handles KindPurgeInvitations jobs.
func PurgeInvitations(service *Service) func(ctx context.Context, _ struct{}) error {
	return func(ctx context.Context, _ struct{}) error {
		_, err := service.PurgeInvitations(ctx)
		return err
	}
}
