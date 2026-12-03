package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/imlargo/medusa/apperr"
)

// ErrInvalidOneTimeToken: the token is unknown, expired, was already used,
// or was replaced by a newer one. The user asks for a new link.
var ErrInvalidOneTimeToken = apperr.Invalid("auth.invalid_one_time_token", "the link is invalid, has expired or was already used")

// ErrOneTimeTokenNotFound is what a [OneTimeTokenStore] returns for a hash
// it does not hold.
var ErrOneTimeTokenNotFound = errors.New("auth: one-time token not found")

// maxOneTimeTokenLength bounds what is hashed and looked up. A token is 26
// characters.
const maxOneTimeTokenLength = 128

// OneTimeToken is a token as the store keeps it: by its hash, never by its
// value.
type OneTimeToken struct {
	// Hash identifies the token. It is unique.
	Hash string

	// Purpose is what the token is for, as given to [NewOneTimeTokens].
	Purpose string

	// Subject is who it was issued to.
	Subject string

	// ExpiresAt is when it stops working if it was not used.
	ExpiresAt time.Time
}

// OneTimeTokenStore keeps one-time tokens until they are used. The
// application implements it on its database, with a table of its own, so
// that issuing and redeeming a token join the transaction of the writes
// around them.
type OneTimeTokenStore interface {
	// Replace stores token and removes every other token with its purpose
	// and its subject, as one atomic step.
	Replace(ctx context.Context, token OneTimeToken) error

	// Take removes the token with hash and returns it, as one atomic step:
	// of two calls with the same hash at most one gets it. An unknown hash
	// is [ErrOneTimeTokenNotFound].
	Take(ctx context.Context, hash string) (OneTimeToken, error)
}

// OneTimeTokens issues the tokens that travel in a link sent to someone, to
// prove that whoever follows the link received it: a password reset, the
// verification of an email address, an invitation.
//
//	resets := auth.NewOneTimeTokens(store, "password.reset", 30*time.Minute)
//
//	// in the job that mails the link
//	token, err := resets.Issue(ctx, userID)
//
//	// in the request that follows it
//	userID, err := resets.Redeem(ctx, token)
//
// A token is 130 random bits, works once and for a limited time, and the
// store holds only its hash: a copy of the table resets no password. A
// subject has one token per purpose at a time: issuing a new one voids the
// one before, so an old mail stops working when a new one is asked for.
//
// A OneTimeTokens has a purpose, hashed into what the store keeps: a token
// issued to verify an address does not reset a password, also when both
// share a table.
//
// It is not a [Tickets]. A ticket carries a signed-in principal for the
// seconds it takes to open a connection, in a store that can lose it. A
// one-time token waits minutes or hours for a person to read a mail, so it
// lives in the database: the redis battery's OneTime is a store for
// tickets, and does not fit here.
type OneTimeTokens struct {
	store   OneTimeTokenStore
	purpose string
	ttl     time.Duration
}

// NewOneTimeTokens issues tokens for purpose that work for ttl, kept in
// store. The purpose names what following the link does, in the
// application's words. It panics on a nil store, an empty purpose or a ttl
// that is not positive, which are wiring mistakes.
func NewOneTimeTokens(store OneTimeTokenStore, purpose string, ttl time.Duration) *OneTimeTokens {
	if store == nil {
		panic("auth: NewOneTimeTokens needs a store")
	}
	if purpose == "" {
		panic("auth: NewOneTimeTokens needs a purpose")
	}
	if ttl <= 0 {
		panic("auth: NewOneTimeTokens needs a positive ttl")
	}
	return &OneTimeTokens{store: store, purpose: purpose, ttl: ttl}
}

// hash is what a token is stored under: its purpose and its value, so the
// store never sees the token and a OneTimeTokens of another purpose never
// finds it.
func (t *OneTimeTokens) hash(token string) string {
	return HashToken(t.purpose + "\x00" + token)
}

// Issue returns a new token for subject and voids the ones issued to it
// before for this purpose. Send the value to the subject and keep it
// nowhere: it is not stored and cannot be read back.
//
// With the context of a transaction of the store's database, the token
// exists only if the transaction commits.
func (t *OneTimeTokens) Issue(ctx context.Context, subject string) (string, error) {
	if subject == "" {
		return "", errors.New("auth: a one-time token needs a subject")
	}

	// 26 characters of base32: 130 bits from crypto/rand.
	token := rand.Text()
	err := t.store.Replace(ctx, OneTimeToken{
		Hash:      t.hash(token),
		Purpose:   t.purpose,
		Subject:   subject,
		ExpiresAt: time.Now().Add(t.ttl),
	})
	if err != nil {
		return "", fmt.Errorf("auth: store one-time token: %w", err)
	}
	return token, nil
}

// Void makes the token the subject holds for this purpose stop working,
// without giving out another. It is for when what a link would allow stops
// being true before the link is used: the address it was mailed to is no
// longer the account's.
//
// It writes even when the subject holds no token: the store keeps one
// token per purpose and subject, and Void stores one that nobody is given
// in that place, which expires like any other. So the subject has to exist
// for a store that checks it, and a token issued after Void works.
//
// Inside a transaction of the application it is undone with it, like Issue.
func (t *OneTimeTokens) Void(ctx context.Context, subject string) error {
	_, err := t.Issue(ctx, subject)
	return err
}

// Redeem uses token up and returns the subject it was issued to. A token
// that is unknown, expired, already used or replaced by a newer one is
// [ErrInvalidOneTimeToken]; any other error is the store's.
//
// Redeem inside the transaction of what the token allows, such as setting
// the new password: if that fails and the transaction rolls back, the token
// is still there for another try.
func (t *OneTimeTokens) Redeem(ctx context.Context, token string) (string, error) {
	if token == "" || len(token) > maxOneTimeTokenLength {
		return "", ErrInvalidOneTimeToken
	}

	stored, err := t.store.Take(ctx, t.hash(token))
	if errors.Is(err, ErrOneTimeTokenNotFound) {
		return "", ErrInvalidOneTimeToken.WithCause(errors.New("one-time token unknown, used or replaced"))
	}
	if err != nil {
		return "", fmt.Errorf("auth: take one-time token: %w", err)
	}
	// The purpose is part of the hash, so this only fails for a store that
	// returned a row it was not asked for.
	if stored.Purpose != t.purpose {
		return "", ErrInvalidOneTimeToken.WithCause(errors.New("one-time token of another purpose"))
	}
	if !time.Now().Before(stored.ExpiresAt) {
		return "", ErrInvalidOneTimeToken.WithCause(errors.New("one-time token expired"))
	}
	return stored.Subject, nil
}
