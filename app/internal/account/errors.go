package account

import (
	"errors"

	"github.com/imlargo/medusa/apperr"
)

// ErrEmailAlreadyVerified is what IssueEmailVerification answers for an
// account that needs no link. No client sees it: the job that mails the
// link takes it as nothing to do.
var ErrEmailAlreadyVerified = errors.New("account: the email is already verified")

// ErrNoEmailChange is what IssueEmailChange answers for an account with no
// change of address waiting. No client sees it either.
var ErrNoEmailChange = errors.New("account: no change of email is waiting")

var (
	// ErrInvalidCredentials: the email and password do not match an account.
	// It is the same for an unknown email and a wrong password, so the login
	// endpoint cannot be used to find out which emails have accounts.
	ErrInvalidCredentials = apperr.Unauthenticated("account.invalid_credentials", "invalid email or password")

	// ErrCurrentSessionUnknown: the access token does not say which session
	// it belongs to, as the ones signed before sessions were listed do not.
	// The client refreshes it and asks again.
	ErrCurrentSessionUnknown = apperr.FailedPrecondition("account.current_session_unknown", "refresh the access token and try again")

	// ErrWrongPassword: the password sent to confirm a change is not the
	// account's. It is not ErrInvalidCredentials: the caller is signed in,
	// and a 401 would tell its client that the session ended.
	ErrWrongPassword = apperr.Invalid("account.wrong_password", "the current password is wrong")

	// ErrEmailChangeTooSoon: the account asked to change its address a
	// moment ago. Each request mails an address the account does not have
	// yet, so they are spaced.
	ErrEmailChangeTooSoon = apperr.ResourceExhausted("account.email_change_too_soon", "a change of address was asked for a moment ago: wait a few minutes before asking again")

	// ErrIdempotencyKeyWithPassword: a request whose body carries a
	// password was sent with an Idempotency-Key. Such a request is never
	// kept to be answered again: what is kept is found by a hash of the
	// body, and a fast hash of a password is not stored.
	ErrIdempotencyKeyWithPassword = apperr.Invalid("account.idempotency_key_with_password", "a request that carries a password cannot be sent with an Idempotency-Key")

	// ErrEmailNotVerified: the route is for accounts whose owner proved the
	// address is theirs. The client offers to send the verification again.
	ErrEmailNotVerified = apperr.PermissionDenied("account.email_not_verified", "verify your email address to do this")

	// ErrPasswordHashFailed: the password could not be hashed, or the stored
	// hash could not be read.
	ErrPasswordHashFailed = apperr.Internal("account.password_hash_failed", "could not process the password")

	// ErrTokenIssueFailed: the session tokens could not be signed.
	ErrTokenIssueFailed = apperr.Internal("account.token_issue_failed", "could not issue the session tokens")
)
