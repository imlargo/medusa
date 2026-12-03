// Package mailtest is a mail.Sender for tests: it keeps every message it is
// asked to send, and sends none.
//
//	outbox := &mailtest.Sender{}
//	// ...run the code under test with outbox as its mail.Sender...
//	if got := outbox.Sent().To("ada@example.com").Subject("Welcome"); len(got) != 1 {
//	    t.Errorf("sent %d welcome messages to ada, want 1", len(got))
//	}
package mailtest

import (
	"context"
	"log/slog"
	"maps"
	netmail "net/mail"
	"slices"
	"strings"
	"sync"

	"github.com/imlargo/medusa/mail"
)

// defaultFrom stands for the sender a real one is configured with
// (mail.WithFrom), so a message that names none is accepted, as it is in
// production.
const defaultFrom = "mailtest@example.invalid"

// validator refuses what the real senders refuse, with the same errors.
var validator = mail.NewLog(slog.New(slog.DiscardHandler), mail.WithFrom(defaultFrom))

// Sender is a mail.Sender that keeps the messages instead of sending them.
// The zero value is ready to use, and it is safe for concurrent use.
//
// A message a real sender would refuse (no recipient, no subject, no body, a
// malformed address) is refused here too, with the same
// mail.ErrInvalidMessage, and is not kept. One difference: a message
// without a From is accepted, as it is by a sender built with mail.WithFrom,
// and kept with its From empty.
type Sender struct {
	mu   sync.Mutex
	sent Messages
	err  error
}

var _ mail.Sender = (*Sender)(nil)

// Send keeps msg, or returns the error given to FailWith. A message that is
// not valid is refused first, as a real sender refuses it before it
// connects.
func (s *Sender) Send(ctx context.Context, msg mail.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := validator.Send(ctx, msg); err != nil {
		return err
	}
	if s.err != nil {
		return s.err
	}

	// The caller may reuse its slices and its map.
	msg.To, msg.Cc, msg.Bcc = slices.Clone(msg.To), slices.Clone(msg.Cc), slices.Clone(msg.Bcc)
	msg.Headers = maps.Clone(msg.Headers)
	s.sent = append(s.sent, msg)
	return nil
}

// FailWith makes every Send of a valid message from now on return err, as a
// server that is down or refuses the message would, and keep nothing. nil
// makes it work again.
func (s *Sender) FailWith(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// Sent returns the messages sent so far, oldest first.
func (s *Sender) Sent() Messages {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent)
}

// Messages is a list of sent messages that can be narrowed down.
type Messages []mail.Message

// To returns the messages that have address among their recipients: To, Cc
// or Bcc. Addresses are compared without their display name and without
// regard to case, so "ada@example.com" finds a message sent to
// "Ada <Ada@Example.com>".
func (m Messages) To(address string) Messages {
	want := bare(address)
	return m.filter(func(msg mail.Message) bool {
		for _, recipients := range [][]string{msg.To, msg.Cc, msg.Bcc} {
			for _, recipient := range recipients {
				if bare(recipient) == want {
					return true
				}
			}
		}
		return false
	})
}

// Subject returns the messages whose subject is subject, exactly.
func (m Messages) Subject(subject string) Messages {
	return m.filter(func(msg mail.Message) bool { return msg.Subject == subject })
}

func (m Messages) filter(keep func(mail.Message) bool) Messages {
	var kept Messages
	for _, msg := range m {
		if keep(msg) {
			kept = append(kept, msg)
		}
	}
	return kept
}

// bare is an address without its display name, in lower case.
func bare(address string) string {
	if parsed, err := netmail.ParseAddress(address); err == nil {
		address = parsed.Address
	}
	return strings.ToLower(strings.TrimSpace(address))
}
