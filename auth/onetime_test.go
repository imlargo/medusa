package auth_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/imlargo/medusa/auth"
)

// tokenTable is a OneTimeTokenStore in memory, with the contract a table
// gives: Replace and Take are each one atomic step.
type tokenTable struct {
	mu     sync.Mutex
	tokens map[string]auth.OneTimeToken
	fail   error
}

func (s *tokenTable) Replace(_ context.Context, token auth.OneTimeToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	if s.tokens == nil {
		s.tokens = map[string]auth.OneTimeToken{}
	}
	for hash, other := range s.tokens {
		if other.Purpose == token.Purpose && other.Subject == token.Subject {
			delete(s.tokens, hash)
		}
	}
	s.tokens[token.Hash] = token
	return nil
}

func (s *tokenTable) Take(_ context.Context, hash string) (auth.OneTimeToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return auth.OneTimeToken{}, s.fail
	}
	token, ok := s.tokens[hash]
	if !ok {
		return auth.OneTimeToken{}, auth.ErrOneTimeTokenNotFound
	}
	delete(s.tokens, hash)
	return token, nil
}

func TestAOneTimeTokenIsRedeemedOnceByTheSubjectItWasIssuedTo(t *testing.T) {
	t.Parallel()
	store := &tokenTable{}
	resets := auth.NewOneTimeTokens(store, "password.reset", time.Hour)
	ctx := t.Context()

	token, err := resets.Issue(ctx, "42")
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}

	// The store holds the hash of the token and never its value.
	if len(store.tokens) != 1 {
		t.Fatalf("the store holds %d tokens, want the one issued", len(store.tokens))
	}
	for hash, stored := range store.tokens {
		if hash == token || stored.Hash == token {
			t.Error("the store holds the token itself, want only its hash")
		}
		if stored.Subject != "42" || stored.Purpose != "password.reset" || time.Until(stored.ExpiresAt) > time.Hour {
			t.Errorf("stored = %+v, want the subject, the purpose and an expiry within the ttl", stored)
		}
	}

	subject, err := resets.Redeem(ctx, token)
	if err != nil || subject != "42" {
		t.Fatalf("Redeem() = %q, %v, want 42", subject, err)
	}
	if _, err := resets.Redeem(ctx, token); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Redeem() a second time = %v, want ErrInvalidOneTimeToken", err)
	}
}

func TestANewOneTimeTokenVoidsTheOneBefore(t *testing.T) {
	t.Parallel()
	resets := auth.NewOneTimeTokens(&tokenTable{}, "password.reset", time.Hour)
	ctx := t.Context()

	first, err := resets.Issue(ctx, "42")
	if err != nil {
		t.Fatal(err)
	}
	other, err := resets.Issue(ctx, "7")
	if err != nil {
		t.Fatal(err)
	}
	second, err := resets.Issue(ctx, "42")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := resets.Redeem(ctx, first); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Redeem() of the token that was replaced = %v, want ErrInvalidOneTimeToken", err)
	}
	if subject, err := resets.Redeem(ctx, second); err != nil || subject != "42" {
		t.Errorf("Redeem() of the new token = %q, %v, want 42", subject, err)
	}
	// Another subject's token is not touched.
	if subject, err := resets.Redeem(ctx, other); err != nil || subject != "7" {
		t.Errorf("Redeem() of another subject's token = %q, %v, want 7", subject, err)
	}
}

// Two kinds of token share a table. One issued to verify an address does
// not reset a password, and issuing one kind leaves the other in place.
func TestAOneTimeTokenOnlyWorksForItsPurpose(t *testing.T) {
	t.Parallel()
	store := &tokenTable{}
	resets := auth.NewOneTimeTokens(store, "password.reset", time.Hour)
	verifications := auth.NewOneTimeTokens(store, "email.verify", time.Hour)
	ctx := t.Context()

	verification, err := verifications.Issue(ctx, "42")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resets.Issue(ctx, "42"); err != nil {
		t.Fatal(err)
	}

	if _, err := resets.Redeem(ctx, verification); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("a verification token redeemed as a reset = %v, want ErrInvalidOneTimeToken", err)
	}
	// Refused, not used up: it still verifies the address.
	if subject, err := verifications.Redeem(ctx, verification); err != nil || subject != "42" {
		t.Errorf("Redeem() by its own purpose = %q, %v, want 42", subject, err)
	}
}

func TestAOneTimeTokenExpires(t *testing.T) {
	t.Parallel()
	resets := auth.NewOneTimeTokens(&tokenTable{}, "password.reset", time.Nanosecond)
	ctx := t.Context()

	token, err := resets.Issue(ctx, "42")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if _, err := resets.Redeem(ctx, token); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Redeem() of an expired token = %v, want ErrInvalidOneTimeToken", err)
	}
}

func TestRedeemRefusesWhatIsNotAToken(t *testing.T) {
	t.Parallel()
	resets := auth.NewOneTimeTokens(&tokenTable{}, "password.reset", time.Hour)

	for name, token := range map[string]string{
		"empty":    "",
		"unknown":  "AAAAAAAAAAAAAAAAAAAAAAAAAA",
		"too long": string(make([]byte, 1024)),
	} {
		if _, err := resets.Redeem(t.Context(), token); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
			t.Errorf("Redeem() of an %s token = %v, want ErrInvalidOneTimeToken", name, err)
		}
	}
}

// A store that fails is not a token that is invalid: the caller would tell
// the user to ask for a new link when the link is fine.
func TestAStoreFailureIsNotAnInvalidToken(t *testing.T) {
	t.Parallel()
	store := &tokenTable{}
	resets := auth.NewOneTimeTokens(store, "password.reset", time.Hour)
	ctx := t.Context()

	token, err := resets.Issue(ctx, "42")
	if err != nil {
		t.Fatal(err)
	}

	down := errors.New("the database is down")
	store.fail = down
	if _, err := resets.Redeem(ctx, token); !errors.Is(err, down) || errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Redeem() with the store down = %v, want the store's error", err)
	}
	if _, err := resets.Issue(ctx, "42"); !errors.Is(err, down) {
		t.Errorf("Issue() with the store down = %v, want the store's error", err)
	}

	store.fail = nil
	if subject, err := resets.Redeem(ctx, token); err != nil || subject != "42" {
		t.Errorf("Redeem() once the store is back = %q, %v, want 42", subject, err)
	}
}

func TestIssueNeedsASubject(t *testing.T) {
	t.Parallel()
	resets := auth.NewOneTimeTokens(&tokenTable{}, "password.reset", time.Hour)
	if _, err := resets.Issue(t.Context(), ""); err == nil {
		t.Error("Issue() with no subject = nil error, want one")
	}
}

func TestNewOneTimeTokensRefusesWiringMistakes(t *testing.T) {
	t.Parallel()
	tests := map[string]func(){
		"no store":   func() { auth.NewOneTimeTokens(nil, "password.reset", time.Hour) },
		"no purpose": func() { auth.NewOneTimeTokens(&tokenTable{}, "", time.Hour) },
		"no ttl":     func() { auth.NewOneTimeTokens(&tokenTable{}, "password.reset", 0) },
	}
	for name, build := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				if recover() == nil {
					t.Error("NewOneTimeTokens() did not panic")
				}
			}()
			build()
		})
	}
}

// A revoked link opens nothing, and the subject can be issued another.
func TestRevokeVoidsTheTokenOfASubject(t *testing.T) {
	tokens := auth.NewOneTimeTokens(&tokenTable{}, "password.reset", time.Hour)
	ctx := t.Context()

	token, err := tokens.Issue(ctx, "7")
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}
	other, err := tokens.Issue(ctx, "8")
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}

	if err := tokens.Revoke(ctx, "7"); err != nil {
		t.Fatalf("Revoke() = %v", err)
	}
	if _, err := tokens.Redeem(ctx, token); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("Redeem() of a revoked token = %v, want ErrInvalidOneTimeToken", err)
	}
	if subject, err := tokens.Redeem(ctx, other); err != nil || subject != "8" {
		t.Errorf("Redeem() of another subject's token = %q, %v, want it to work", subject, err)
	}

	if err := tokens.Revoke(ctx, "9"); err != nil {
		t.Errorf("Revoke() for a subject with no token = %v, want nil", err)
	}
	again, err := tokens.Issue(ctx, "7")
	if err != nil {
		t.Fatalf("Issue() after a revoke = %v", err)
	}
	if subject, err := tokens.Redeem(ctx, again); err != nil || subject != "7" {
		t.Errorf("Redeem() of a token issued after a revoke = %q, %v, want it to work", subject, err)
	}
}
