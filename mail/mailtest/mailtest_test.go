package mailtest_test

import (
	"errors"
	"testing"

	"github.com/imlargo/medusa/mail"
	"github.com/imlargo/medusa/mail/mailtest"
)

func welcome(to ...string) mail.Message {
	return mail.Message{To: to, Subject: "Welcome", Text: "Your account is ready."}
}

func TestSenderKeepsWhatItIsSent(t *testing.T) {
	t.Parallel()
	var outbox mailtest.Sender
	ctx := t.Context()

	if got := outbox.Sent(); len(got) != 0 {
		t.Fatalf("Sent() before anything was sent = %v", got)
	}

	recipients := []string{"ada@example.com"}
	if err := outbox.Send(ctx, welcome(recipients...)); err != nil {
		t.Fatalf("Send() = %v", err)
	}
	recipients[0] = "changed@example.com" // the caller reuses its slice

	reset := mail.Message{To: []string{"Grace <Grace@Example.com>"}, Cc: []string{"ada@example.com"}, Subject: "Reset your password", HTML: "<p>Link</p>"}
	if err := outbox.Send(ctx, reset); err != nil {
		t.Fatalf("Send() = %v", err)
	}

	sent := outbox.Sent()
	if len(sent) != 2 || sent[0].Subject != "Welcome" || sent[1].Subject != "Reset your password" {
		t.Fatalf("Sent() = %+v, want the two messages in the order they were sent", sent)
	}
	if sent[0].To[0] != "ada@example.com" {
		t.Errorf("the kept message changed with the caller's slice: To = %v", sent[0].To)
	}

	tests := []struct {
		name string
		got  mailtest.Messages
		want int
	}{
		{"a recipient in To or Cc", sent.To("ada@example.com"), 2},
		{"an address written with a name and in another case", sent.To("grace@example.com"), 1},
		{"a display name in the search", sent.To("Grace Hopper <grace@example.com>"), 1},
		{"nobody", sent.To("nobody@example.com"), 0},
		{"a subject", sent.Subject("Welcome"), 1},
		{"a recipient and a subject", sent.To("ada@example.com").Subject("Reset your password"), 1},
		{"a subject nobody got", sent.Subject("welcome"), 0},
	}
	for _, tt := range tests {
		if len(tt.got) != tt.want {
			t.Errorf("%s: found %d messages, want %d", tt.name, len(tt.got), tt.want)
		}
	}
}

// A fake that accepts what the real senders refuse lets a broken message
// pass its test and fail in production.
func TestSenderRefusesWhatARealSenderRefuses(t *testing.T) {
	t.Parallel()
	var outbox mailtest.Sender

	tests := []struct {
		name string
		msg  mail.Message
	}{
		{"no recipient", mail.Message{Subject: "Welcome", Text: "Hello"}},
		{"no subject", mail.Message{To: []string{"ada@example.com"}, Text: "Hello"}},
		{"no body", mail.Message{To: []string{"ada@example.com"}, Subject: "Welcome"}},
		{"a recipient that is not an address", mail.Message{To: []string{"ada"}, Subject: "Welcome", Text: "Hello"}},
	}
	for _, tt := range tests {
		err := outbox.Send(t.Context(), tt.msg)
		if !errors.Is(err, mail.ErrInvalidMessage) || !mail.IsPermanent(err) {
			t.Errorf("%s: Send() = %v, want a permanent mail.ErrInvalidMessage", tt.name, err)
		}
	}
	if got := outbox.Sent(); len(got) != 0 {
		t.Errorf("Sent() = %+v, want nothing: every message was refused", got)
	}
}

func TestSenderFailsWhenToldTo(t *testing.T) {
	t.Parallel()
	var outbox mailtest.Sender
	ctx := t.Context()

	down := errors.New("the server did not answer")
	outbox.FailWith(down)
	if err := outbox.Send(ctx, welcome("ada@example.com")); !errors.Is(err, down) {
		t.Errorf("Send() = %v, want the error given to FailWith", err)
	}
	if got := outbox.Sent(); len(got) != 0 {
		t.Errorf("Sent() = %+v, want nothing while failing", got)
	}

	// What is wrong with the message comes first, as it does before a real
	// sender connects.
	if err := outbox.Send(ctx, mail.Message{Subject: "Welcome", Text: "Hello"}); !errors.Is(err, mail.ErrInvalidMessage) {
		t.Errorf("Send() of a message without a recipient = %v, want mail.ErrInvalidMessage", err)
	}

	outbox.FailWith(nil)
	if err := outbox.Send(ctx, welcome("ada@example.com")); err != nil {
		t.Errorf("Send() after FailWith(nil) = %v", err)
	}
	if got := outbox.Sent(); len(got) != 1 {
		t.Errorf("Sent() = %+v, want the one message sent after it recovered", got)
	}
}
