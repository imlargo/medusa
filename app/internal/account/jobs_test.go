package account_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/imlargo/medusa/mail"
	"github.com/imlargo/medusa/mail/mailtest"
	"github.com/imlargo/medusa/postgres/events"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/mails"
	"github.com/imlargo/medusa/app/internal/user"
)

// templates loads the app's mail templates, as the container does.
func templates(t *testing.T) *mail.Templates {
	t.Helper()
	loaded, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}
	return loaded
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

	// The outbox refuses what a real sender refuses, so a message it keeps
	// is one that can be sent.
	outbox := &mailtest.Sender{}
	if err := account.Welcome(users, outbox, templates(t))(ctx, registered(created.ID)); err != nil {
		t.Fatalf("Welcome() = %v", err)
	}

	sent := outbox.Sent().To("ada@example.com").Subject("Welcome")
	if len(outbox.Sent()) != 1 || len(sent) != 1 {
		t.Fatalf("sent = %+v, want one welcome, to ada@example.com", outbox.Sent())
	}
	// The message is the template's, in both forms.
	if !strings.Contains(sent[0].Text, "You signed up as ada@example.com.") || !strings.Contains(sent[0].HTML, "<strong>ada@example.com</strong>") {
		t.Errorf("the welcome = %+v, want the text and the HTML of its template", sent[0])
	}
}

func TestWelcomeSkipsADeletedAccount(t *testing.T) {
	t.Parallel()
	users := user.NewRepository(pgtest.New(t, migrations.FS))

	outbox := &mailtest.Sender{}
	if err := account.Welcome(users, outbox, templates(t))(t.Context(), registered(404)); err != nil {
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
			err := account.Welcome(users, outbox, templates(t))(ctx, registered(created.ID))
			if err == nil {
				t.Fatal("Welcome() = nil, want the send's error")
			}
			if got := queue.IsPermanent(err); got != tt.permanent {
				t.Errorf("queue.IsPermanent(%v) = %v, want %v", err, got, tt.permanent)
			}
		})
	}
}

// The reset mail follows the same rule as every mail: a server that is
// down is tried again, with a new link, and an address the server refuses
// is not.
func TestSendPasswordResetRetriesOnlyWhatARetryCanFix(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	ctx := t.Context()
	if _, err := svc.Register(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Fatalf("Register() = %v", err)
	}

	outbox := &mailtest.Sender{}
	handle := account.SendPasswordReset(svc, outbox, templates(t), "https://app.example.com/reset-password")
	job := account.PasswordResetJob{Email: "ada@example.com"}

	outbox.FailWith(errors.New("connection refused"))
	if err := handle(ctx, job); err == nil || queue.IsPermanent(err) {
		t.Errorf("SendPasswordReset() with the server down = %v, want an error worth a retry", err)
	}
	outbox.FailWith(fmt.Errorf("%w: no such mailbox", mail.ErrInvalidMessage))
	if err := handle(ctx, job); !queue.IsPermanent(err) {
		t.Errorf("SendPasswordReset() with a refused message = %v, want a permanent error", err)
	}

	outbox.FailWith(nil)
	if err := handle(ctx, job); err != nil {
		t.Fatalf("SendPasswordReset() = %v", err)
	}
	if sent := outbox.Sent().To("ada@example.com").Subject("Reset your password"); len(sent) != 1 {
		t.Errorf("sent %+v, want one reset link", outbox.Sent())
	}
}

// Whoever changed the password may change the address next, before the
// notice is sent: it still goes to the owner, at the address the account
// had when the password changed.
func TestPasswordNoticeGoesToTheAddressOfTheChange(t *testing.T) {
	t.Parallel()
	users := user.NewRepository(pgtest.New(t, migrations.FS))
	ctx := t.Context()

	created, err := users.Create(ctx, "mallory@example.com", "hash")
	if err != nil {
		t.Fatalf("create the user: %v", err)
	}

	outbox := &mailtest.Sender{}
	notice := account.PasswordNotice(users, outbox, templates(t))
	changed := events.Event[account.PasswordChanged]{Data: account.PasswordChanged{UserID: created.ID, Email: "ada@example.com", SignedIn: true}}
	if err := notice(ctx, changed); err != nil {
		t.Fatalf("PasswordNotice() = %v", err)
	}
	if sent := outbox.Sent().To("ada@example.com").Subject("Your password was changed"); len(outbox.Sent()) != 1 || len(sent) != 1 {
		t.Fatalf("sent = %+v, want one notice, to the address of the event", outbox.Sent())
	}

	// An event published before it carried the address.
	old := events.Event[account.PasswordChanged]{Data: account.PasswordChanged{UserID: created.ID}}
	if err := notice(ctx, old); err != nil {
		t.Fatalf("PasswordNotice() for an event without an address = %v", err)
	}
	if sent := outbox.Sent().To("mallory@example.com"); len(sent) != 1 {
		t.Errorf("sent = %+v, want the notice of an old event at the account's address", outbox.Sent())
	}
}

// The notice of a changed address says what changed then, whatever the
// account is by the time it is sent, and is sent for an account that is
// gone.
func TestEmailNoticeSaysWhatTheEventSays(t *testing.T) {
	t.Parallel()
	users := user.NewRepository(pgtest.New(t, migrations.FS))

	outbox := &mailtest.Sender{}
	changed := events.Event[account.EmailChanged]{Data: account.EmailChanged{UserID: 404, OldEmail: "ada@example.com", NewEmail: "ada@new.example.com"}}
	if err := account.EmailNotice(users, outbox, templates(t))(t.Context(), changed); err != nil {
		t.Fatalf("EmailNotice() = %v", err)
	}
	sent := outbox.Sent().To("ada@example.com").Subject("Your email address was changed")
	if len(sent) != 1 || !strings.Contains(sent[0].Text, "ada@new.example.com") {
		t.Errorf("sent = %+v, want one notice to the old address that names the new one", outbox.Sent())
	}
}

func TestProviderNoticeGoesToTheOwnerOfTheAccount(t *testing.T) {
	t.Parallel()
	outbox := &mailtest.Sender{}
	linked := events.Event[account.ProviderLinked]{Data: account.ProviderLinked{UserID: 7, Email: "ada@example.com", Provider: "google"}}
	if err := account.ProviderNotice(outbox, templates(t))(t.Context(), linked); err != nil {
		t.Fatalf("ProviderNotice() = %v", err)
	}
	sent := outbox.Sent().To("ada@example.com").Subject("A sign-in provider was linked to your account")
	if len(sent) != 1 || !strings.Contains(sent[0].Text, "An account at google") {
		t.Errorf("sent = %+v, want one notice that names the provider", outbox.Sent())
	}
}
