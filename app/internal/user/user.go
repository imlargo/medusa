// Package user is the user aggregate: the account record, the rules every
// account follows, the errors those rules produce, and its storage.
package user

import (
	"strings"
	"time"
)

// User is an account. Password holds the password's hash and is never
// serialized.
type User struct {
	ID        int64     `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	Email    string `json:"email"`
	Password string `json:"-"`

	// EmailVerifiedAt is when the owner proved the address is theirs, by
	// following the link mailed to it. nil until then.
	EmailVerifiedAt *time.Time `json:"email_verified_at"`

	// PendingEmail is the address the account asked to change to. It
	// replaces Email when the link mailed to it is followed. Empty when no
	// change is waiting.
	PendingEmail string `json:"pending_email,omitempty"`
}

// EmailVerified reports whether the owner proved the address is theirs.
func (u User) EmailVerified() bool { return u.EmailVerifiedAt != nil }

// NormalizeEmail is the form every email is stored and looked up in: emails
// are case-insensitive and surrounding spaces are never part of one. The
// repository applies it, so no caller can store or search a variant.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}
