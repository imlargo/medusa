package account

import (
	"context"
	"errors"
	"time"

	"github.com/imlargo/medusa/mail"
	"github.com/imlargo/medusa/postgres/events"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/user"
)

// EventRegistered is published when an account is created.
const EventRegistered = "account.registered"

// Registered is the data of an EventRegistered event.
type Registered struct {
	UserID int64 `json:"user_id"`
}

// Names of this feature's jobs and subscribers.
const (
	// SubscriberWelcome reacts to EventRegistered.
	SubscriberWelcome = "account.welcome"

	// KindPurgeSessions runs daily and deletes expired refresh tokens.
	KindPurgeSessions = "account.purge_sessions"
)

// Welcome reacts to a new account with a welcome email. A delivery that runs
// twice sends two: the mail server has no way to tell.
func Welcome(users *user.Repository, sender mail.Sender) func(ctx context.Context, event events.Event[Registered]) error {
	return func(ctx context.Context, event events.Event[Registered]) error {
		account, err := users.Get(ctx, event.Data.UserID)
		if errors.Is(err, user.ErrNotFound) {
			// The account was deleted before its welcome: nobody to write to.
			return nil
		}
		if err != nil {
			return err
		}

		err = sender.Send(ctx, mail.Message{
			To:      []string{account.Email},
			Subject: "Welcome",
			Text:    "Your account is ready.\n",
		})
		if mail.IsPermanent(err) {
			// The address does not exist or the message is malformed: the
			// same send fails the same way.
			return queue.Permanent(err)
		}
		return err
	}
}

// PurgeSessionsJob is the payload of a KindPurgeSessions job. It carries
// nothing: a purge deletes whatever has expired when it runs.
type PurgeSessionsJob struct{}

// JobDefaults bounds a purge: one stuck behind a lock gives its place in the
// worker back, and is tried again.
func (PurgeSessionsJob) JobDefaults() queue.Defaults {
	return queue.Defaults{Timeout: time.Minute}
}

// PurgeSessions handles KindPurgeSessions jobs.
func PurgeSessions(service *Service) func(ctx context.Context, _ PurgeSessionsJob) error {
	return func(ctx context.Context, _ PurgeSessionsJob) error {
		return service.PurgeExpiredSessions(ctx)
	}
}
