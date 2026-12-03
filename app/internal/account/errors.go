package account

import "github.com/imlargo/medusa/apperr"

var (
	// ErrInvalidCredentials: the email and password do not match an account.
	// It is the same for an unknown email and a wrong password, so the login
	// endpoint cannot be used to find out which emails have accounts.
	ErrInvalidCredentials = apperr.Unauthenticated("account.invalid_credentials", "invalid email or password")

	// ErrCurrentSessionUnknown: the access token does not say which session
	// it belongs to, as the ones signed before sessions were listed do not.
	// The client refreshes it and asks again.
	ErrCurrentSessionUnknown = apperr.FailedPrecondition("account.current_session_unknown", "refresh the access token and try again")

	// ErrPasswordHashFailed: the password could not be hashed, or the stored
	// hash could not be read.
	ErrPasswordHashFailed = apperr.Internal("account.password_hash_failed", "could not process the password")

	// ErrTokenIssueFailed: the session tokens could not be signed.
	ErrTokenIssueFailed = apperr.Internal("account.token_issue_failed", "could not issue the session tokens")
)
