package account_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/imlargo/medusa/mail"
	"github.com/imlargo/medusa/mail/mailtest"
	"github.com/imlargo/medusa/postgres/events"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/user"
)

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

	// The outbox refuses what a real sender refuses, so a message it keeps
	// is one that can be sent.
	outbox := &mailtest.Sender{}
	if err := account.Welcome(users, outbox)(ctx, registered(created.ID)); err != nil {
		t.Fatalf("Welcome() = %v", err)
	}

	if sent := outbox.Sent(); len(sent) != 1 || len(sent.To("ada@example.com")) != 1 {
		t.Fatalf("sent = %+v, want one message, to ada@example.com", sent)
	}
}

func TestWelcomeSkipsADeletedAccount(t *testing.T) {
	t.Parallel()
	users := user.NewRepository(pgtest.New(t, migrations.FS))

	outbox := &mailtest.Sender{}
	if err := account.Welcome(users, outbox)(t.Context(), registered(404)); err != nil {
		t.Fatalf("Welcome() = %v, want nil for an account that is gone", err)
	}
	if sent := outbox.Sent(); len(sent) != 0 {
		t.Errorf("sent = %+v, want nothing", sent)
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
			outbox := &mailtest.Sender{}
			outbox.FailWith(tt.err)
			err := account.Welcome(users, outbox)(ctx, registered(created.ID))
			if err == nil {
				t.Fatal("Welcome() = nil, want the send's error")
			}
			if got := queue.IsPermanent(err); got != tt.permanent {
				t.Errorf("queue.IsPermanent(%v) = %v, want %v", err, got, tt.permanent)
			}
		})
	}
}
