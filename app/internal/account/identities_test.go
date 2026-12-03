package account_test

import (
	"errors"
	"sync"
	"testing"

	"github.com/imlargo/medusa/auth/oidc"
	"github.com/imlargo/medusa/postgres/events/eventstest"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/user"
)

// atGoogle is an account at a provider, as the provider vouched for it.
func atGoogle(subject, email string, verified bool) oidc.Identity {
	return oidc.Identity{Provider: oidc.NameGoogle, Subject: subject, Email: email, EmailVerified: verified, Name: "Ada"}
}

// wantUser fails the test unless a sign-in succeeded as the user with id.
func wantUser(t *testing.T, signedIn *account.Session, err error, id int64, what string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s = %v", what, err)
	}
	if signedIn.User.ID != id {
		t.Errorf("%s signed in user %d, want %d", what, signedIn.User.ID, id)
	}
}

func TestAProviderAccountNobodyKnowsBecomesANewVerifiedAccount(t *testing.T) {
	t.Parallel()
	svc, pool, _ := newAccount(t)
	ctx := t.Context()

	signedIn, err := svc.SignInWith(ctx, atGoogle("g-grace", "Grace@Example.com", true))
	if err != nil {
		t.Fatalf("SignInWith() = %v", err)
	}
	if signedIn.User.Email != "grace@example.com" || !signedIn.User.EmailVerified() {
		t.Errorf("SignInWith() user = %+v, want grace@example.com, verified: the provider checked the address", signedIn.User)
	}
	if signedIn.Tokens.AccessToken == "" || signedIn.Tokens.RefreshToken == "" {
		t.Error("SignInWith() returned no tokens")
	}

	// The account exists like any other: whoever reacts to a registration
	// hears of it. The other event is the account newAccount registered.
	heard := false
	for _, registered := range eventstest.Published[account.Registered](t, pool, account.EventRegistered) {
		heard = heard || registered.Data.UserID == signedIn.User.ID
	}
	if !heard {
		t.Errorf("no %s event was published for the new account", account.EventRegistered)
	}

	// It has no password: none signs in, the empty one included.
	for _, guess := range []string{"", "correct horse"} {
		if _, err := svc.Login(ctx, "grace@example.com", guess, ""); !errors.Is(err, account.ErrInvalidCredentials) {
			t.Errorf("Login() with %q of an account that has no password = %v, want ErrInvalidCredentials", guess, err)
		}
	}

	// The provider's account is the same one next time, whatever it calls
	// itself by then.
	again, err := svc.SignInWith(ctx, atGoogle("g-grace", "renamed@example.com", false))
	wantUser(t, again, err, signedIn.User.ID, "SignInWith() again, under another email")
}

func TestAProviderAccountSignsInToTheAccountOfItsEmailOnlyWhenBothAreVerified(t *testing.T) {
	t.Parallel()
	svc, pool, ada := newAccount(t)
	ctx := t.Context()

	// The provider did not check the address: it says nothing about whose
	// account this is.
	if _, err := svc.SignInWith(ctx, atGoogle("g-ada", "ada@example.com", false)); !errors.Is(err, account.ErrProviderEmailUnverified) {
		t.Errorf("SignInWith() with an email the provider did not verify = %v, want ErrProviderEmailUnverified", err)
	}
	if _, err := svc.SignInWith(ctx, oidc.Identity{Provider: oidc.NameGitHub, Subject: "42"}); !errors.Is(err, account.ErrProviderEmailUnverified) {
		t.Errorf("SignInWith() with no email = %v, want ErrProviderEmailUnverified", err)
	}

	// The account never proved its address: whoever registered it may not
	// be the one who reads that mailbox, and knows its password.
	if _, err := svc.SignInWith(ctx, atGoogle("g-ada", "ada@example.com", true)); !errors.Is(err, account.ErrProviderNotLinked) {
		t.Errorf("SignInWith() to an account with an unverified address = %v, want ErrProviderNotLinked", err)
	}

	if err := user.NewRepository(pool).MarkEmailVerified(ctx, ada.User.ID); err != nil {
		t.Fatal(err)
	}
	signedIn, err := svc.SignInWith(ctx, atGoogle("g-ada", "ADA@example.com", true))
	wantUser(t, signedIn, err, ada.User.ID, "SignInWith() with both addresses verified")
	// Linked from then on: no second account, and the password still works.
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); err != nil {
		t.Errorf("Login() with the password after a provider was linked = %v", err)
	}
	if published := eventstest.Published[account.Registered](t, pool, account.EventRegistered); len(published) != 1 {
		t.Errorf("published %+v, want no new account", published)
	}
}

func TestASignedInAccountLinksAProviderWhateverTheEmails(t *testing.T) {
	t.Parallel()
	svc, pool, ada := newAccount(t)
	ctx := t.Context()
	// Another address than the account's, and not verified: the session is
	// what allows the link.
	work := atGoogle("g-work", "ada@work.example", false)

	if err := svc.LinkIdentity(ctx, ada.User.ID, sessionOf(t, ada.Tokens.AccessToken), work); err != nil {
		t.Fatalf("LinkIdentity() = %v", err)
	}
	if err := svc.LinkIdentity(ctx, ada.User.ID, sessionOf(t, ada.Tokens.AccessToken), work); err != nil {
		t.Errorf("LinkIdentity() of the account already linked = %v, want nothing to change", err)
	}
	signedIn, err := svc.SignInWith(ctx, work)
	wantUser(t, signedIn, err, ada.User.ID, "SignInWith() the linked account")
	// The owner is told, once: linking it again was not a new link.
	if told := eventstest.Published[account.ProviderLinked](t, pool, account.EventProviderLinked); len(told) != 1 || told[0].Data.UserID != ada.User.ID || told[0].Data.Email != "ada@example.com" || told[0].Data.Provider != oidc.NameGoogle {
		t.Errorf("published %+v, want one notice of the link, for ada@example.com", told)
	}

	if err := svc.LinkIdentity(ctx, ada.User.ID, sessionOf(t, ada.Tokens.AccessToken), atGoogle("g-personal", "ada@example.com", true)); !errors.Is(err, account.ErrProviderAlreadyLinked) {
		t.Errorf("LinkIdentity() of a second account of the provider = %v, want ErrProviderAlreadyLinked", err)
	}

	grace, err := svc.Register(ctx, "grace@example.com", "another passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.LinkIdentity(ctx, grace.User.ID, sessionOf(t, grace.Tokens.AccessToken), work); !errors.Is(err, account.ErrProviderAccountTaken) {
		t.Errorf("LinkIdentity() of an account that signs in to someone else = %v, want ErrProviderAccountTaken", err)
	}
	// The same subject at another provider is another account.
	if err := svc.LinkIdentity(ctx, grace.User.ID, sessionOf(t, grace.Tokens.AccessToken), oidc.Identity{Provider: oidc.NameGitHub, Subject: "g-work"}); err != nil {
		t.Errorf("LinkIdentity() of the same subject at another provider = %v", err)
	}
}

// Whoever knew the password may have linked a provider account of their
// own. The owner's reset ends that with the password and the sessions.
func TestAPasswordResetRemovesTheLinksOfTheAccount(t *testing.T) {
	t.Parallel()
	svc, pool, ada := newAccount(t)
	ctx := t.Context()
	if err := user.NewRepository(pool).MarkEmailVerified(ctx, ada.User.ID); err != nil {
		t.Fatal(err)
	}

	theirs := atGoogle("g-mallory", "mallory@example.com", true)
	if err := svc.LinkIdentity(ctx, ada.User.ID, sessionOf(t, ada.Tokens.AccessToken), theirs); err != nil {
		t.Fatalf("LinkIdentity() = %v", err)
	}

	_, reset, err := svc.IssuePasswordReset(ctx, "ada@example.com")
	if err != nil {
		t.Fatalf("IssuePasswordReset() = %v", err)
	}
	if err := svc.ResetPassword(ctx, reset, "a new passphrase"); err != nil {
		t.Fatalf("ResetPassword() = %v", err)
	}

	// An access token outlives the reset that ended its session by a few
	// minutes. It links nothing: the link would outlive the reset.
	if err := svc.LinkIdentity(ctx, ada.User.ID, sessionOf(t, ada.Tokens.AccessToken), atGoogle("g-again", "mallory@example.com", true)); !errors.Is(err, account.ErrCurrentSessionUnknown) {
		t.Errorf("LinkIdentity() from a session the reset ended = %v, want ErrCurrentSessionUnknown", err)
	}
	if err := svc.LinkIdentity(ctx, ada.User.ID, "", theirs); !errors.Is(err, account.ErrCurrentSessionUnknown) {
		t.Errorf("LinkIdentity() from a token that names no session = %v, want ErrCurrentSessionUnknown", err)
	}

	// The provider account is nobody's now: it signs in to an account of
	// its own, not to the one it was linked to.
	signedIn, err := svc.SignInWith(ctx, theirs)
	if err != nil {
		t.Fatalf("SignInWith() after the reset = %v", err)
	}
	if signedIn.User.ID == ada.User.ID {
		t.Errorf("SignInWith() after the reset signed in to user %d, want the link gone with the password", ada.User.ID)
	}

	// The owner's own provider account, with the address of the account,
	// is linked again by signing in.
	mine, err := svc.SignInWith(ctx, atGoogle("g-ada", "ada@example.com", true))
	wantUser(t, mine, err, ada.User.ID, "SignInWith() the owner's provider account after the reset")
}

// The first sign-ins of one provider account arrive together, from two
// tabs or a double click: one creates the user and the link, and the
// others find them instead of failing on what the first just wrote.
func TestFirstSignInsOfAProviderAccountAtOnceAreOneAccount(t *testing.T) {
	t.Parallel()
	svc, pool, _ := newAccount(t)
	ctx := t.Context()
	grace := atGoogle("g-grace", "grace@example.com", true)

	const tabs = 8
	ids, errs := make([]int64, tabs), make([]error, tabs)
	var wg sync.WaitGroup
	for i := range tabs {
		wg.Go(func() {
			signedIn, err := svc.SignInWith(ctx, grace)
			if err == nil {
				ids[i] = signedIn.User.ID
			}
			errs[i] = err
		})
	}
	wg.Wait()

	for i := range tabs {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("SignInWith() at once = users %v, errors %v, want the same user every time", ids, errs)
		}
	}
	if published := eventstest.Published[account.Registered](t, pool, account.EventRegistered); len(published) != 2 {
		t.Errorf("published %d registrations, want the one of the test's account and one for the provider account", len(published))
	}
}
