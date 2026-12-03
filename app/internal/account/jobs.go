package account

import (
	"context"
	"errors"
	"time"

	"github.com/imlargo/medusa/mail"
	"github.com/imlargo/medusa/postgres/events"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/mails"
	"github.com/imlargo/medusa/app/internal/user"
)

// EventRegistered is published when an account is created.
const EventRegistered = "account.registered"

// Registered is the data of an EventRegistered event.
type Registered struct {
	UserID int64 `json:"user_id"`
}

// SubscriberWelcome is the name of the subscriber that reacts to
// EventRegistered.
const SubscriberWelcome = "account.welcome"

// SubscriberVerifyEmail is the name of the subscriber that reacts to
// EventRegistered with the link that verifies the new account's address.
const SubscriberVerifyEmail = "account.verify_email"

// MailConcurrency is shared by every job that sends a message: the mail
// server takes a few connections from one sender, and a burst of sign-ups
// on many workers would otherwise have all of them refused together. The
// kinds below declare it, and the subscribers that send mail are given it
// where they are subscribed (registerJobs in bootstrap/worker.go).
var MailConcurrency = queue.Concurrency{Key: "mail", Limit: 4}

// KindEmailVerification mails the verification link again, when the
// account asks for it.
var KindEmailVerification = queue.Kind[EmailVerificationJob]{Name: "account.email_verification", Timeout: time.Minute, Concurrency: MailConcurrency}

// EmailVerificationJob is the payload of a KindEmailVerification job.
type EmailVerificationJob struct {
	UserID int64 `json:"user_id"`
}

// EventPasswordChanged is published when the password of an account is
// replaced, through a reset or by its signed-in owner.
const EventPasswordChanged = "account.password_changed"

// PasswordChanged is the data of an EventPasswordChanged event.
type PasswordChanged struct {
	UserID int64 `json:"user_id"`

	// Email is the address the account had when the password changed,
	// where the notice goes: not the one it has when the notice is sent,
	// which whoever changed the password may have changed too. Empty in
	// events published before it was added.
	Email string `json:"email,omitempty"`

	// SignedIn is true when the password was changed from a session of the
	// account, which stays signed in, and false for a reset, which signs
	// every session out.
	SignedIn bool `json:"signed_in,omitempty"`
}

// KindEmailChange mails the link that confirms the address an account
// asked to change to.
var KindEmailChange = queue.Kind[EmailChangeJob]{Name: "account.email_change", Timeout: time.Minute, Concurrency: MailConcurrency}

// EmailChangeJob is the payload of a KindEmailChange job. The address is
// not in it: the handler mails the one that is pending when it runs.
type EmailChangeJob struct {
	UserID int64 `json:"user_id"`
}

// EventEmailChanged is published when the address of an account is
// replaced.
const EventEmailChanged = "account.email_changed"

// EmailChanged is the data of an EventEmailChanged event.
type EmailChanged struct {
	UserID int64 `json:"user_id"`
	// OldEmail is the address the account had until now, and NewEmail the
	// one it got.
	OldEmail string `json:"old_email"`
	NewEmail string `json:"new_email,omitempty"`
}

// EventProviderLinked is published when an account at an identity provider
// is linked to a user that already existed: from the account, or by a
// sign-in whose verified email is the user's.
const EventProviderLinked = "account.provider_linked"

// ProviderLinked is the data of an EventProviderLinked event.
type ProviderLinked struct {
	UserID int64 `json:"user_id"`
	// Email is the address the account had when the provider was linked,
	// where the notice goes.
	Email    string `json:"email"`
	Provider string `json:"provider"`
}

// SubscriberProviderNotice is the name of the subscriber that tells the
// owner of an account that a provider was linked to it.
const SubscriberProviderNotice = "account.provider_notice"

// SubscriberEmailNotice is the name of the subscriber that tells the old
// address of an account that it was replaced.
const SubscriberEmailNotice = "account.email_notice"

// SubscriberPasswordNotice is the name of the subscriber that tells the
// owner of an account that its password changed.
const SubscriberPasswordNotice = "account.password_notice"

// KindPasswordReset mails a reset link to an address, if it has an account.
// The lookup is here and not in the request, so the request takes the same
// time for every address.
//
// It has a queue of its own: anyone can cause these without signing in, and
// a flood of them must not delay the jobs of the default queue.
var KindPasswordReset = queue.Kind[PasswordResetJob]{Name: "account.password_reset", Queue: QueuePublic, Timeout: time.Minute, Concurrency: MailConcurrency}

// QueuePublic holds the jobs a request without credentials can cause.
const QueuePublic = "public"

// PasswordResetJob is the payload of a KindPasswordReset job.
type PasswordResetJob struct {
	// Email is the address as it was asked for, normalized. It may belong
	// to nobody.
	Email string `json:"email"`
}

// KindPurgeSessions runs daily and deletes expired refresh tokens, expired
// one-time tokens and stale counts of failed sign-ins. A run that takes
// this long is stuck, behind a lock or on
// a table that outgrew one statement: it gives its place in the worker back
// and is tried again.
var KindPurgeSessions = queue.Kind[struct{}]{Name: "account.purge_sessions", Timeout: 5 * time.Minute}

// Welcome reacts to a new account with a welcome email. A delivery that runs
// twice sends two: the mail server has no way to tell.
func Welcome(users *user.Repository, sender mail.Sender, templates *mail.Templates) func(ctx context.Context, event events.Event[Registered]) error {
	return func(ctx context.Context, event events.Event[Registered]) error {
		account, err := users.Get(ctx, event.Data.UserID)
		if errors.Is(err, user.ErrNotFound) {
			// The account was deleted before its welcome: nobody to write to.
			return nil
		}
		if err != nil {
			return err
		}

		// Rendered here and not where the account was created: a retry
		// writes what the account says now.
		msg, err := mails.Welcome.Render(templates, mails.WelcomeData{Email: account.Email})
		return send(ctx, sender, account.Email, msg, err)
	}
}

// SendPasswordReset handles KindPasswordReset jobs: it mails a link to
// resetURL with a new token, to an address that has an account, and does
// nothing for one that has none. A run that is repeated mails a new link
// and voids the one before.
func SendPasswordReset(service *Service, sender mail.Sender, templates *mail.Templates, resetURL string) func(ctx context.Context, job PasswordResetJob) error {
	return func(ctx context.Context, job PasswordResetJob) error {
		account, token, err := service.IssuePasswordReset(ctx, job.Email)
		if errors.Is(err, user.ErrNotFound) {
			// Nobody to write to, and nobody to tell: the request already
			// answered as it does for every address.
			return nil
		}
		if err != nil {
			return err
		}

		msg, err := mails.PasswordReset.Render(templates, mails.PasswordResetData{
			// In the fragment, which a browser sends to no server: the
			// token stays out of access logs and Referer headers.
			Link:    resetURL + "#token=" + token,
			Minutes: int(PasswordResetTTL.Minutes()),
		})
		// To the address the account has, not the one that was typed.
		return send(ctx, sender, account.Email, msg, err)
	}
}

// VerifyNewAccount reacts to a new account with the link that verifies its
// address, to a page at verifyURL.
func VerifyNewAccount(service *Service, sender mail.Sender, templates *mail.Templates, verifyURL string) func(ctx context.Context, event events.Event[Registered]) error {
	return func(ctx context.Context, event events.Event[Registered]) error {
		return sendEmailVerification(ctx, service, sender, templates, verifyURL, event.Data.UserID)
	}
}

// SendEmailVerification handles KindEmailVerification jobs.
func SendEmailVerification(service *Service, sender mail.Sender, templates *mail.Templates, verifyURL string) func(ctx context.Context, job EmailVerificationJob) error {
	return func(ctx context.Context, job EmailVerificationJob) error {
		return sendEmailVerification(ctx, service, sender, templates, verifyURL, job.UserID)
	}
}

// sendEmailVerification mails a new verification link to the account, and
// does nothing for one that is gone or already verified. A run that is
// repeated mails a new link and voids the one before.
func sendEmailVerification(ctx context.Context, service *Service, sender mail.Sender, templates *mail.Templates, verifyURL string, userID int64) error {
	account, token, err := service.IssueEmailVerification(ctx, userID)
	if errors.Is(err, user.ErrNotFound) || errors.Is(err, ErrEmailAlreadyVerified) {
		return nil
	}
	if err != nil {
		return err
	}

	msg, err := mails.VerifyEmail.Render(templates, mails.VerifyEmailData{
		Email: account.Email,
		// In the fragment, like the link of a reset.
		Link:  verifyURL + "#token=" + token,
		Hours: int(EmailVerificationTTL.Hours()),
	})
	return send(ctx, sender, account.Email, msg, err)
}

// PasswordNotice reacts to a changed password with a mail to the owner of
// the account, who may not be the one who changed it. It goes to the
// address the account had at that moment.
func PasswordNotice(users *user.Repository, sender mail.Sender, templates *mail.Templates) func(ctx context.Context, event events.Event[PasswordChanged]) error {
	return func(ctx context.Context, event events.Event[PasswordChanged]) error {
		address := event.Data.Email
		if address == "" {
			// An event from before it carried the address.
			account, err := users.Get(ctx, event.Data.UserID)
			if errors.Is(err, user.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			address = account.Email
		}

		msg, err := mails.PasswordChanged.Render(templates, mails.PasswordChangedData{Email: address, SignedIn: event.Data.SignedIn})
		return send(ctx, sender, address, msg, err)
	}
}

// SendEmailChange handles KindEmailChange jobs: it mails a link to
// changeURL with a new token to the address the account asked to change
// to, and does nothing for an account that is gone or waits on no change. A
// run that is repeated mails a new link and voids the one before.
func SendEmailChange(service *Service, sender mail.Sender, templates *mail.Templates, changeURL string) func(ctx context.Context, job EmailChangeJob) error {
	return func(ctx context.Context, job EmailChangeJob) error {
		account, token, err := service.IssueEmailChange(ctx, job.UserID)
		if errors.Is(err, user.ErrNotFound) || errors.Is(err, ErrNoEmailChange) {
			return nil
		}
		if err != nil {
			return err
		}

		msg, err := mails.EmailChange.Render(templates, mails.EmailChangeData{
			OldEmail: account.Email,
			NewEmail: account.PendingEmail,
			// In the fragment, like the link of a reset.
			Link:    changeURL + "#token=" + token,
			Minutes: int(EmailChangeTTL.Minutes()),
		})
		return send(ctx, sender, account.PendingEmail, msg, err)
	}
}

// EmailNotice reacts to a changed address with a mail to the old one,
// whose reader may not be the one who changed it. It says what the event
// says, whatever the account is by the time it is sent.
func EmailNotice(users *user.Repository, sender mail.Sender, templates *mail.Templates) func(ctx context.Context, event events.Event[EmailChanged]) error {
	return func(ctx context.Context, event events.Event[EmailChanged]) error {
		changedTo := event.Data.NewEmail
		if changedTo == "" {
			// An event from before it carried the new address.
			account, err := users.Get(ctx, event.Data.UserID)
			if errors.Is(err, user.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			changedTo = account.Email
		}

		msg, err := mails.EmailChanged.Render(templates, mails.EmailChangedData{OldEmail: event.Data.OldEmail, NewEmail: changedTo})
		return send(ctx, sender, event.Data.OldEmail, msg, err)
	}
}

// ProviderNotice reacts to a linked provider with a mail to the owner of
// the account, who may not be the one who linked it.
func ProviderNotice(sender mail.Sender, templates *mail.Templates) func(ctx context.Context, event events.Event[ProviderLinked]) error {
	return func(ctx context.Context, event events.Event[ProviderLinked]) error {
		msg, err := mails.ProviderLinked.Render(templates, mails.ProviderLinkedData{Email: event.Data.Email, Provider: event.Data.Provider})
		return send(ctx, sender, event.Data.Email, msg, err)
	}
}

// send mails a rendered message to address, and says which failures a
// retry cannot fix.
func send(ctx context.Context, sender mail.Sender, address string, msg mail.Message, renderErr error) error {
	if renderErr != nil {
		// The template was rendered with its sample when it was loaded, so
		// this is data it cannot take: the same on every attempt.
		return queue.Permanent(renderErr)
	}
	msg.To = []string{address}

	err := sender.Send(ctx, msg)
	if mail.IsPermanent(err) {
		// The address does not exist or the message is malformed: the same
		// send fails the same way.
		return queue.Permanent(err)
	}
	return err
}

// PurgeSessions handles KindPurgeSessions jobs. Each table is a step: a run
// that timed out on the third does not clear the first two again.
func PurgeSessions(service *Service) func(ctx context.Context, _ struct{}) error {
	return func(ctx context.Context, _ struct{}) error {
		for _, purge := range service.purges() {
			if err := queue.Step(ctx, purge.name, purge.run); err != nil {
				return err
			}
		}
		return nil
	}
}
