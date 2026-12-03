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
	"github.com/imlargo/medusa/postgres/queue"
)

// Concurrency is shared by every job that sends a message, of whichever
// feature: the mail server takes a few connections from one sender, and a
// burst of sign-ups on many workers would otherwise have all of them
// refused together. The kinds that send mail declare it, and the
// subscribers that do are given it where they are subscribed (registerJobs
// in bootstrap/worker.go).
var Concurrency = queue.Concurrency{Key: "mail", Limit: 4}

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
	// SignedIn is true when the password was changed from a session of the
	// account, which stays signed in. False for a reset.
	SignedIn bool
}

// EmailChangeData is what the message that confirms a new address says.
type EmailChangeData struct {
	// OldEmail is the address the account has, and NewEmail the one it
	// asked for, where the message goes.
	OldEmail string
	NewEmail string
	// Link opens the page that confirms the change. It carries the token.
	Link string
	// Minutes is how long the link works.
	Minutes int
}

// EmailChange is sent to the address an account asked to change to.
var EmailChange = mail.Template[EmailChangeData]{
	Name:   "email_change",
	Sample: EmailChangeData{OldEmail: "ada@example.com", NewEmail: "ada@new.example.com", Link: "https://app.example.com/change-email#token=EXAMPLETOKENEXAMPLETOKEN23", Minutes: 60},
}

// EmailChangedData is what the notice of a changed address says.
type EmailChangedData struct {
	// OldEmail is the address the account had, where the notice goes, and
	// NewEmail the one it has now.
	OldEmail string
	NewEmail string
}

// EmailChanged is sent to the old address of an account after it was
// replaced.
var EmailChanged = mail.Template[EmailChangedData]{
	Name:   "email_changed",
	Sample: EmailChangedData{OldEmail: "ada@example.com", NewEmail: "ada@new.example.com"},
}

// PasswordChanged is sent to the owner of an account after its password
// was changed.
var PasswordChanged = mail.Template[PasswordChangedData]{
	Name:   "password_changed",
	Sample: PasswordChangedData{Email: "ada@example.com", SignedIn: true},
}

// ProviderLinkedData is what the notice of a linked provider says.
type ProviderLinkedData struct {
	// Email is the address of the account, and Provider the name of the
	// provider whose account now signs in to it.
	Email    string
	Provider string
}

// ProviderLinked is sent to the owner of an account after an account at
// an identity provider was linked to it.
var ProviderLinked = mail.Template[ProviderLinkedData]{
	Name:   "provider_linked",
	Sample: ProviderLinkedData{Email: "ada@example.com", Provider: "google"},
}

// InvitationData is what the invitation to an organization says.
type InvitationData struct {
	// Organization is the name of the organization.
	Organization string
	// Role is what the address is invited as.
	Role string
	// Link opens the page that accepts or declines. It carries the token.
	Link string
	// Days is how long the link works.
	Days int
}

// Invitation is sent to an address that was invited to an organization,
// which may have no account yet.
var Invitation = mail.Template[InvitationData]{
	Name:   "invitation",
	Sample: InvitationData{Organization: "Analytical Engines", Role: "member", Link: "https://app.example.com/invitation#token=EXAMPLETOKENEXAMPLETOKEN23", Days: 7},
}

// declared lists every message. A template file that none of them names
// keeps the app from starting.
var declared = []mail.Declaration{
	Welcome,
	VerifyEmail,
	PasswordReset,
	PasswordChanged,
	EmailChange,
	EmailChanged,
	ProviderLinked,
	Invitation,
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
