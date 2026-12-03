// Package mails holds the messages the app sends: one template per message,
// in templates/, with the layout they share. A feature renders the message
// it sends with the declaration here and the data type next to it.
//
// It imports no feature, so any feature can send any message.
package mails

import (
	"embed"
	"fmt"
	"io/fs"

	"github.com/imlargo/medusa/mail"
)

//go:embed templates/*.txt templates/*.html
var files embed.FS

// WelcomeData is what the welcome message says.
type WelcomeData struct {
	// Email is the address the account was created with.
	Email string
}

// Welcome is sent once to a new account.
var Welcome = mail.Template[WelcomeData]{
	Name:   "welcome",
	Sample: WelcomeData{Email: "ada@example.com"},
}

// VerifyEmailData is what the message that verifies an address says.
type VerifyEmailData struct {
	// Email is the address being verified.
	Email string
	// Link opens the page that verifies it. It carries the token.
	Link string
	// Hours is how long the link works.
	Hours int
}

// VerifyEmail is sent to a new account, and again when it asks.
var VerifyEmail = mail.Template[VerifyEmailData]{
	Name:   "verify_email",
	Sample: VerifyEmailData{Email: "ada@example.com", Link: "https://app.example.com/verify-email#token=EXAMPLETOKENEXAMPLETOKEN23", Hours: 24},
}

// PasswordResetData is what the password reset message says.
type PasswordResetData struct {
	// Link opens the page where the new password is chosen. It carries the
	// token.
	Link string
	// Minutes is how long the link works.
	Minutes int
}

// PasswordReset is sent when someone asks to reset the password of an
// account.
var PasswordReset = mail.Template[PasswordResetData]{
	Name:   "password_reset",
	Sample: PasswordResetData{Link: "https://app.example.com/reset-password#token=EXAMPLETOKENEXAMPLETOKEN23", Minutes: 30},
}

// PasswordChangedData is what the notice of a changed password says.
type PasswordChangedData struct {
	// Email is the address of the account.
	Email string
}

// PasswordChanged is sent to the owner of an account after its password
// was changed.
var PasswordChanged = mail.Template[PasswordChangedData]{
	Name:   "password_changed",
	Sample: PasswordChangedData{Email: "ada@example.com"},
}

// declared lists every message. A template file that none of them names
// keeps the app from starting.
var declared = []mail.Declaration{
	Welcome,
	VerifyEmail,
	PasswordReset,
	PasswordChanged,
}

// Load parses every template and renders each with its sample, so a
// template that would fail when its message is sent fails here, at startup
// and in the test of this package.
func Load() (*mail.Templates, error) {
	dir, err := fs.Sub(files, "templates")
	if err != nil {
		return nil, fmt.Errorf("open the mail templates: %w", err)
	}
	return mail.LoadTemplates(dir, declared)
}
