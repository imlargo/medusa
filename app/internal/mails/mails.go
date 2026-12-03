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

// declared lists every message. A template file that none of them names
// keeps the app from starting.
var declared = []mail.Declaration{
	Welcome,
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
