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

	// ErrProviderUnknown: the sign-in names a provider the application does
	// not have, or has not configured.
	ErrProviderUnknown = apperr.NotFound("account.provider_unknown", "this sign-in provider is not available")

	// ErrInvalidSignInCode: the code a sign-in at a provider ended with is
	// unknown, expired or already used. It is not a 401: the route that
	// links a provider is called by a signed-in client, which would take
	// one as the end of its session.
	ErrInvalidSignInCode = apperr.Invalid("account.invalid_sign_in_code", "the sign-in code is invalid or expired: start the sign-in again")

	// ErrInvalidSignInStart: the sign-in at a provider was started without
	// the challenge that ties its code to the page that started it, or for
	// something a sign-in is not for. A mistake of the frontend.
	ErrInvalidSignInStart = apperr.Invalid("account.invalid_sign_in_start", "start the sign-in with a challenge, and to sign in or to link")

	// ErrProviderEmailUnverified: the provider account is linked to no
	// user, and the provider did not verify an email for it, so it says
	// nothing about whose account it is. The user signs in with a password
	// and links the provider from the account.
	ErrProviderEmailUnverified = apperr.PermissionDenied("account.provider_email_unverified", "the provider did not verify an email address for this account: sign in with your password and link the provider from your account")

	// ErrProviderNotLinked: an account with the provider's email exists,
	// and nobody proved that its address belongs to its owner. Signing the
	// provider account in to it would hand it to whoever registered the
	// address first. The user signs in with a password and links the
	// provider from the account.
	ErrProviderNotLinked = apperr.Conflict("account.provider_not_linked", "an account with this email address exists: sign in with its password and link the provider from your account")

	// ErrProviderAccountTaken: the provider account being linked already
	// signs in to another user.
	ErrProviderAccountTaken = apperr.Conflict("account.provider_account_taken", "this provider account is already linked to another account")

	// ErrProviderAlreadyLinked: the user already has another account of the
	// provider linked.
	ErrProviderAlreadyLinked = apperr.Conflict("account.provider_already_linked", "your account already has another account of this provider linked")

	// ErrPasswordHashFailed: the password could not be hashed, or the stored
	// hash could not be read.
	ErrPasswordHashFailed = apperr.Internal("account.password_hash_failed", "could not process the password")

	// ErrTokenIssueFailed: the session tokens could not be signed.
	ErrTokenIssueFailed = apperr.Internal("account.token_issue_failed", "could not issue the session tokens")
)
