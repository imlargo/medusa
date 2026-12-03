package mails_test

import (
	"strings"
	"testing"

	"github.com/imlargo/medusa/app/internal/mails"
)

// Load renders every template with its sample: this is the test that finds
// a template that does not parse, reads a field its data does not have, or
// was never declared.
func TestEveryTemplateLoads(t *testing.T) {
	t.Parallel()
	if _, err := mails.Load(); err != nil {
		t.Fatalf("Load() = %v", err)
	}
}

func TestTheWelcomeMessageNamesTheAccount(t *testing.T) {
	t.Parallel()
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}

	msg, err := mails.Welcome.Render(templates, mails.WelcomeData{Email: "grace@example.com"})
	if err != nil {
		t.Fatalf("Render() = %v", err)
	}
	if msg.Subject != "Welcome" {
		t.Errorf("Subject = %q, want Welcome", msg.Subject)
	}
	if !strings.Contains(msg.Text, "You signed up as grace@example.com.") {
		t.Errorf("Text = %q, want it to name the address", msg.Text)
	}
	// The layout wraps both forms.
	if !strings.Contains(msg.HTML, "<strong>grace@example.com</strong>") || !strings.HasPrefix(msg.HTML, "<!doctype html>") {
		t.Errorf("HTML = %q, want the address inside the layout", msg.HTML)
	}
	if !strings.HasSuffix(msg.Text, "-- \nMedusa example API\n") {
		t.Errorf("Text = %q, want it to end with the layout's signature", msg.Text)
	}
}

// The reset link is data in an href: html/template lets an http or https
// link through as it is, fragment included.
func TestTheResetMessageCarriesItsLink(t *testing.T) {
	t.Parallel()
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}

	const link = "https://app.example.com/reset-password#token=ABCDEFGHIJKLMNOPQRSTUVWX23"
	msg, err := mails.PasswordReset.Render(templates, mails.PasswordResetData{Link: link, Minutes: 30})
	if err != nil {
		t.Fatalf("Render() = %v", err)
	}
	if !strings.Contains(msg.Text, "\n"+link+"\n") || !strings.Contains(msg.Text, "for 30 minutes") {
		t.Errorf("Text = %q, want the link on a line of its own and how long it works", msg.Text)
	}
	if !strings.Contains(msg.HTML, `href="`+link+`"`) {
		t.Errorf("HTML = %q, want the link in an href", msg.HTML)
	}
}
