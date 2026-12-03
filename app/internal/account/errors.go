package account

import (
	"errors"

	"github.com/imlargo/medusa/apperr"
)

// ErrEmailAlreadyVerified is what IssueEmailVerification answers for an
// account that needs no link. No client sees it: the job that mails the
// link takes it as nothing to do.
var ErrEmailAlreadyVerified = errors.New("account: the email is already verified")

var (
	// ErrInvalidCredentials: the email and password do not match an account.
	// It is the same for an unknown email and a wrong password, so the login
	// endpoint cannot be used to find out which emails have accounts.
	ErrInvalidCredentials = apperr.Unauthenticated("account.invalid_credentials", "invalid email or password")

	// ErrEmailNotVerified: the route is for accounts whose owner proved the
	// address is theirs. The client offers to send the verification again.
	ErrEmailNotVerified = apperr.PermissionDenied("account.email_not_verified", "verify your email address to do this")

	// ErrPasswordHashFailed: the password could not be hashed, or the stored
	// hash could not be read.
	ErrPasswordHashFailed = apperr.Internal("account.password_hash_failed", "could not process the password")

	// ErrTokenIssueFailed: the session tokens could not be signed.
	ErrTokenIssueFailed = apperr.Internal("account.token_issue_failed", "could not issue the session tokens")
)
