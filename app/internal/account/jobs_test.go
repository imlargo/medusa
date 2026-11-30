package account_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/imlargo/medusa/mail"
	"github.com/imlargo/medusa/postgres/events"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/user"
)

// outbox is a mail.Sender that keeps what it is asked to send, and fails
// with err when it has one.
type outbox struct {
	sent []mail.Message
	err  error
}

func (o *outbox) Send(_ context.Context, msg mail.Message) error {
	if o.err != nil {
		return o.err
	}
	o.sent = append(o.sent, msg)
	return nil
}

func registered(userID int64) events.Event[account.Registered] {
	return events.Event[account.Registered]{ID: "evt-1", Name: account.EventRegistered, Data: account.Registered{UserID: userID}}
}

func TestWelcomeWritesToTheNewAccount(t *testing.T) {
	t.Parallel()
	users := user.NewRepository(pgtest.New(t, migrations.FS))
	ctx := t.Context()

	created, err := users.Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatalf("create the user: %v", err)
	}

	sender := &outbox{}
	if err := account.Welcome(users, sender)(ctx, registered(created.ID)); err != nil {
		t.Fatalf("Welcome() = %v", err)
	}

	if len(sender.sent) != 1 || len(sender.sent[0].To) != 1 || sender.sent[0].To[0] != "ada@example.com" {
		t.Fatalf("sent = %+v, want one message to ada@example.com", sender.sent)
	}
	if err := sender.sent[0].Validate(); err != nil {
		t.Errorf("the welcome message is not valid: %v", err)
	}
}

func TestWelcomeSkipsADeletedAccount(t *testing.T) {
	t.Parallel()
	users := user.NewRepository(pgtest.New(t, migrations.FS))

	sender := &outbox{}
	if err := account.Welcome(users, sender)(t.Context(), registered(404)); err != nil {
		t.Fatalf("Welcome() = %v, want nil for an account that is gone", err)
	}
	if len(sender.sent) != 0 {
		t.Errorf("sent = %+v, want nothing", sender.sent)
	}
}

func TestWelcomeRetriesOnlyWhatARetryCanFix(t *testing.T) {
	t.Parallel()
	users := user.NewRepository(pgtest.New(t, migrations.FS))
	ctx := t.Context()

	created, err := users.Create(ctx, "ada@example.com", "hash")
	if err != nil {
		t.Fatalf("create the user: %v", err)
	}

	tests := []struct {
		name      string
		err       error
		permanent bool
	}{
		{"the message is refused for good", fmt.Errorf("%w: no sender", mail.ErrInvalidMessage), true},
		{"the server did not answer", context.DeadlineExceeded, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := account.Welcome(users, &outbox{err: tt.err})(ctx, registered(created.ID))
			if err == nil {
				t.Fatal("Welcome() = nil, want the send's error")
			}
			if got := queue.IsPermanent(err); got != tt.permanent {
				t.Errorf("queue.IsPermanent(%v) = %v, want %v", err, got, tt.permanent)
			}
		})
	}
}
