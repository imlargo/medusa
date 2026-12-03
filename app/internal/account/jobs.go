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

// KindPurgeSessions runs daily and deletes expired refresh tokens. A run
// that takes this long is stuck, behind a lock or on a table that outgrew
// one statement: it gives its place in the worker back and is tried again.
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
		if err != nil {
			// The template was rendered with its sample when it was loaded,
			// so this is data it cannot take: the same on every attempt.
			return queue.Permanent(err)
		}
		msg.To = []string{account.Email}

		err = sender.Send(ctx, msg)
		if mail.IsPermanent(err) {
			// The address does not exist or the message is malformed: the
			// same send fails the same way.
			return queue.Permanent(err)
		}
		return err
	}
}

// PurgeSessions handles KindPurgeSessions jobs.
func PurgeSessions(service *Service) func(ctx context.Context, _ struct{}) error {
	return func(ctx context.Context, _ struct{}) error {
		return service.PurgeExpiredSessions(ctx)
	}
}
