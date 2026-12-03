package account_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/auth/password"
	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/events/eventstest"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/postgres/queue/queuetest"
	"github.com/imlargo/medusa/redis"
	"github.com/imlargo/medusa/redis/redistest"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/identity"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/throttle"
	"github.com/imlargo/medusa/app/internal/token"
	"github.com/imlargo/medusa/app/internal/user"
)

func newService(t *testing.T) (*account.Service, *auth.JWT[int64]) {
	t.Helper()
	tokens := auth.MustNewJWT[int64](strings.Repeat("s", 32))
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	return account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), tokens, time.Minute, time.Hour, 0), tokens
}

func TestRegisterThenLogin(t *testing.T) {
	t.Parallel()
	svc, tokens := newService(t)
	ctx := t.Context()

	registered, err := svc.Register(ctx, "Ada@Example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}

	claims, err := tokens.Parse(registered.Tokens.AccessToken)
	if err != nil || claims.Subject != registered.User.ID {
		t.Errorf("access token = %v (subject %v), want one for user %d", err, claims, registered.User.ID)
	}

	loggedIn, err := svc.Login(ctx, "ada@example.com", "correct horse", "")
	if err != nil {
		t.Fatalf("Login() = %v", err)
	}
	if loggedIn.User.ID != registered.User.ID {
		t.Errorf("Login() user = %d, want %d", loggedIn.User.ID, registered.User.ID)
	}
}

// An unknown email and a wrong password must be indistinguishable.
func TestLoginFailuresAreIndistinguishable(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	ctx := t.Context()

	if _, err := svc.Register(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Fatalf("Register() = %v", err)
	}

	for name, creds := range map[string][2]string{
		"wrong password": {"ada@example.com", "battery staple"},
		"unknown email":  {"nobody@example.com", "correct horse"},
	} {
		if _, err := svc.Login(ctx, creds[0], creds[1], ""); !errors.Is(err, account.ErrInvalidCredentials) {
			t.Errorf("Login(%s) = %v, want ErrInvalidCredentials", name, err)
		}
	}
}

func TestRegisterTwiceIsEmailTaken(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	ctx := t.Context()

	if _, err := svc.Register(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Fatalf("Register() = %v", err)
	}
	if _, err := svc.Register(ctx, " ADA@example.com", "another passphrase"); !errors.Is(err, user.ErrEmailTaken) {
		t.Errorf("second Register() = %v, want user.ErrEmailTaken", err)
	}
}

// The policy is checked before anything is stored: a password it rejects is
// the client's input to fix, with the rule it broke.
func TestRegisterAppliesThePasswordPolicy(t *testing.T) {
	t.Parallel()
	svc := account.NewService(store.New(nil), user.NewRepository(nil), session.NewRepository(nil), token.NewRepository(nil), identity.NewRepository(nil), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)

	if _, err := svc.Register(t.Context(), "ada@example.com", "too short"); !errors.Is(err, password.ErrTooShort) {
		t.Errorf("Register() with 9 characters = %v, want password.ErrTooShort", err)
	}
	if _, err := svc.Register(t.Context(), "ada@example.com", strings.Repeat("a", 129)); !errors.Is(err, password.ErrTooLong) {
		t.Errorf("Register() with 129 characters = %v, want password.ErrTooLong", err)
	}
}

// An account from before argon2id has a bcrypt hash. It still signs in, and
// signing in is when its hash is replaced.
func TestLoginUpgradesAnOldHash(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	users := user.NewRepository(pool)
	svc := account.NewService(store.New(pool), users, session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
	ctx := t.Context()

	legacy, err := bcrypt.GenerateFromPassword([]byte("an old password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	created, err := users.Create(ctx, "old@example.com", string(legacy))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Login(ctx, "old@example.com", "an old password", ""); err != nil {
		t.Fatalf("Login() with a bcrypt hash = %v, want it to sign in", err)
	}

	stored, err := users.Get(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored.Password, "$argon2id$") {
		t.Errorf("stored hash = %q, want it replaced with argon2id", stored.Password[:10])
	}
	if _, err := svc.Login(ctx, "old@example.com", "an old password", ""); err != nil {
		t.Errorf("Login() after the upgrade = %v, want it to sign in", err)
	}
}

// Me answers from a cache, and a write to the user drops the cached copy.
// It is dropped when the write commits: a write that rolled back leaves the
// copy, which is still right, and never a moment earlier.
func TestMeForgetsACachedUserWhenItsWriteCommits(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	cache := redis.NewCache[user.User](redistest.New(t), slog.New(slog.DiscardHandler), redistest.Prefix(t), time.Minute)
	users := user.NewRepository(pool)
	shared := store.New(pool)
	svc := account.NewService(shared, users, session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, account.WithUserCache(cache))
	ctx := t.Context()

	// A bcrypt hash, so that signing in rewrites the user's row.
	legacy, err := bcrypt.GenerateFromPassword([]byte("an old password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	created, err := users.Create(ctx, "cached@example.com", string(legacy))
	if err != nil {
		t.Fatal(err)
	}
	key := strconv.FormatInt(created.ID, 10)

	first, err := svc.Me(ctx, created.ID)
	if err != nil {
		t.Fatalf("Me() = %v", err)
	}
	if first.Password != "" {
		t.Error("Me() returned the password's hash")
	}
	if _, found, err := cache.Get(ctx, key); err != nil || !found {
		t.Fatalf("cache after Me(): found %v, %v; want the user", found, err)
	}

	rolledBack := errors.New("the rest of the transaction fails")
	err = shared.WithTx(ctx, func(ctx context.Context) error {
		if _, err := svc.Login(ctx, "cached@example.com", "an old password", ""); err != nil {
			return err
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("WithTx() = %v, want %v", err, rolledBack)
	}
	if _, found, _ := cache.Get(ctx, key); !found {
		t.Error("the cached user was dropped for a write that rolled back")
	}

	if _, err := svc.Login(ctx, "cached@example.com", "an old password", ""); err != nil {
		t.Fatalf("Login() = %v", err)
	}
	if _, found, _ := cache.Get(ctx, key); found {
		t.Error("the cached user outlived the committed write")
	}
	after, err := svc.Me(ctx, created.ID)
	if err != nil {
		t.Fatalf("Me() = %v", err)
	}
	if !after.UpdatedAt.After(first.UpdatedAt) {
		t.Errorf("Me() after the write has updated_at %v, want later than %v", after.UpdatedAt, first.UpdatedAt)
	}
}

// Asking for a second link voids the first: an old mail found later resets
// nothing.
func TestANewResetLinkVoidsTheOneBefore(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	ctx := t.Context()

	if _, err := svc.Register(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Fatalf("Register() = %v", err)
	}
	_, first, err := svc.IssuePasswordReset(ctx, "ada@example.com")
	if err != nil {
		t.Fatalf("IssuePasswordReset() = %v", err)
	}
	_, second, err := svc.IssuePasswordReset(ctx, "Ada@Example.com")
	if err != nil {
		t.Fatalf("second IssuePasswordReset() = %v", err)
	}

	if err := svc.ResetPassword(ctx, first, "a brand new passphrase"); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("ResetPassword() with the older link = %v, want auth.ErrInvalidOneTimeToken", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); err != nil {
		t.Errorf("Login() after a refused reset = %v, want the password unchanged", err)
	}
	if err := svc.ResetPassword(ctx, second, "a brand new passphrase"); err != nil {
		t.Errorf("ResetPassword() with the newer link = %v", err)
	}
}

func TestNoResetLinkForAnAddressWithoutAnAccount(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)

	if _, _, err := svc.IssuePasswordReset(t.Context(), "nobody@example.com"); !errors.Is(err, user.ErrNotFound) {
		t.Errorf("IssuePasswordReset() = %v, want user.ErrNotFound", err)
	}
}

// Each sign-in is a session the user can see and end. The access token
// says which one a request comes from.
func TestSessionsAreListedAndEnded(t *testing.T) {
	t.Parallel()
	svc, tokens := newService(t)
	ctx := t.Context()

	phone, err := svc.Register(session.WithUserAgent(ctx, "phone"), "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	laptop, err := svc.Login(session.WithUserAgent(ctx, "laptop"), "ada@example.com", "correct horse", "")
	if err != nil {
		t.Fatalf("Login() = %v", err)
	}
	userID := phone.User.ID

	sessionOf := func(access string) string {
		t.Helper()
		claims, err := tokens.Parse(access)
		if err != nil || claims.Session == "" {
			t.Fatalf("Parse() = %+v, %v, want an access token that names its session", claims, err)
		}
		return claims.Session
	}
	onPhone, onLaptop := sessionOf(phone.Tokens.AccessToken), sessionOf(laptop.Tokens.AccessToken)
	if onPhone == onLaptop {
		t.Fatal("two sign-ins share a session, want one each")
	}

	sessions, err := svc.Sessions(ctx, userID, onLaptop)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("Sessions() = %+v, %v, want two", sessions, err)
	}
	for _, one := range sessions {
		wantAgent, wantCurrent := "phone", false
		if one.ID == onLaptop {
			wantAgent, wantCurrent = "laptop", true
		}
		if one.UserAgent != wantAgent || one.Current != wantCurrent || one.StartedAt.IsZero() {
			t.Errorf("session = %+v, want the %s, current %v", one, wantAgent, wantCurrent)
		}
	}

	// A refresh stays in its session.
	refreshed, err := svc.Refresh(ctx, phone.Tokens.RefreshToken)
	if err != nil || sessionOf(refreshed.AccessToken) != onPhone {
		t.Fatalf("Refresh() = %v, want new tokens of the phone's session", err)
	}

	// Without a session in the token there is nothing to keep.
	if err := svc.EndOtherSessions(ctx, userID, ""); !errors.Is(err, account.ErrCurrentSessionUnknown) {
		t.Errorf("EndOtherSessions() with no current session = %v, want ErrCurrentSessionUnknown", err)
	}
	if err := svc.EndOtherSessions(ctx, userID, onLaptop); err != nil {
		t.Fatalf("EndOtherSessions() = %v", err)
	}
	if _, err := svc.Refresh(ctx, refreshed.RefreshToken); !errors.Is(err, auth.ErrInvalidRefreshToken) {
		t.Errorf("Refresh() of a session that was ended = %v, want auth.ErrInvalidRefreshToken", err)
	}
	if _, err := svc.Refresh(ctx, laptop.Tokens.RefreshToken); err != nil {
		t.Errorf("Refresh() of the session that was kept = %v", err)
	}

	if err := svc.EndSession(ctx, userID, onPhone); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("EndSession() of a session already ended = %v, want session.ErrNotFound", err)
	}
	if err := svc.EndSession(ctx, userID+1000, onLaptop); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("EndSession() of someone else's session = %v, want session.ErrNotFound", err)
	}
	if err := svc.EndSession(ctx, userID, onLaptop); err != nil {
		t.Errorf("EndSession() = %v", err)
	}
	if left, err := svc.Sessions(ctx, userID, ""); err != nil || len(left) != 0 {
		t.Errorf("Sessions() = %+v, %v, want none left", left, err)
	}

	// A token that names a session that ended keeps nothing: "all but that
	// one" would be all of them.
	again, err := svc.Login(ctx, "ada@example.com", "correct horse", "")
	if err != nil {
		t.Fatalf("Login() = %v", err)
	}
	if err := svc.EndOtherSessions(ctx, userID, onLaptop); !errors.Is(err, account.ErrCurrentSessionUnknown) {
		t.Errorf("EndOtherSessions() from a session that ended = %v, want ErrCurrentSessionUnknown", err)
	}
	if _, err := svc.Refresh(ctx, again.Tokens.RefreshToken); err != nil {
		t.Errorf("Refresh() of the session the refused call left alone = %v", err)
	}
}

// Someone registers an address that is not theirs. The owner of the mailbox
// gets the link, and following it verifies nothing: they have no session of
// that account, and the session of another account does not count. A
// sign-in at a provider with that address links nothing meanwhile. The
// owner takes the account with a reset, which ends the registrant's
// password and sessions and verifies the address.
func TestTheOwnerOfAMailboxDoesNotVerifyAnAccountSomeoneElseRegistered(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	ctx := t.Context()

	registrant, err := svc.Register(ctx, "grace@example.com", "the registrant's own")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	_, link, err := svc.IssueEmailVerification(ctx, registrant.User.ID)
	if err != nil {
		t.Fatalf("IssueEmailVerification() = %v", err)
	}

	// Grace reads the mail, signed in to an account of her own.
	grace, err := svc.Register(ctx, "grace@work.example", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	if err := svc.VerifyEmail(ctx, grace.User.ID, link); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Fatalf("VerifyEmail() with the link of another account = %v, want auth.ErrInvalidOneTimeToken", err)
	}
	for _, id := range []int64{registrant.User.ID, grace.User.ID} {
		if me, err := svc.Me(ctx, id); err != nil || me.EmailVerified() {
			t.Fatalf("Me(%d) = %+v, %v, want an address nobody verified", id, me, err)
		}
	}
	if _, err := svc.SignInWith(ctx, atGoogle("g-grace", "grace@example.com", true)); !errors.Is(err, account.ErrProviderNotLinked) {
		t.Fatalf("SignInWith() for an address nobody verified = %v, want ErrProviderNotLinked", err)
	}

	// She takes the account that has her address with a reset.
	_, reset, err := svc.IssuePasswordReset(ctx, "grace@example.com")
	if err != nil {
		t.Fatalf("IssuePasswordReset() = %v", err)
	}
	if err := svc.ResetPassword(ctx, reset, "grace's new password"); err != nil {
		t.Fatalf("ResetPassword() = %v", err)
	}
	if _, err := svc.Login(ctx, "grace@example.com", "the registrant's own", ""); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() by the registrant after the reset = %v, want ErrInvalidCredentials", err)
	}
	if _, err := svc.Refresh(ctx, registrant.Tokens.RefreshToken); !errors.Is(err, auth.ErrInvalidRefreshToken) {
		t.Errorf("Refresh() of the registrant's session after the reset = %v, want auth.ErrInvalidRefreshToken", err)
	}
	owner, err := svc.Login(ctx, "grace@example.com", "grace's new password", "")
	if err != nil {
		t.Fatalf("Login() by the owner after the reset = %v", err)
	}
	if owner.User.ID != registrant.User.ID || !owner.User.EmailVerified() {
		t.Errorf("the owner signed in to %+v, want the account of the reset with its address verified", owner.User)
	}
}

// A link refused for the session of another account is not used up: its
// own account still verifies with it.
func TestALinkRefusedForAnotherAccountStaysGoodForItsOwn(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	ctx := t.Context()

	ada, err := svc.Register(ctx, "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	other, err := svc.Register(ctx, "grace@example.com", "battery staple")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	_, link, err := svc.IssueEmailVerification(ctx, ada.User.ID)
	if err != nil {
		t.Fatalf("IssueEmailVerification() = %v", err)
	}

	if err := svc.VerifyEmail(ctx, other.User.ID, link); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Fatalf("VerifyEmail() by another account = %v, want auth.ErrInvalidOneTimeToken", err)
	}
	if err := svc.VerifyEmail(ctx, ada.User.ID, link); err != nil {
		t.Fatalf("VerifyEmail() by its account, after the refusal = %v", err)
	}
	if me, err := svc.Me(ctx, ada.User.ID); err != nil || !me.EmailVerified() {
		t.Errorf("Me() = %+v, %v, want a verified address", me, err)
	}
	if me, err := svc.Me(ctx, other.User.ID); err != nil || me.EmailVerified() {
		t.Errorf("Me() of the other account = %+v, %v, want an address nobody verified", me, err)
	}
}

// Sending the verification again voids the link sent before, and an
// account that is gone gets none.
func TestANewVerificationLinkVoidsTheOneBefore(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	ctx := t.Context()

	registered, err := svc.Register(ctx, "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	_, first, err := svc.IssueEmailVerification(ctx, registered.User.ID)
	if err != nil {
		t.Fatalf("IssueEmailVerification() = %v", err)
	}
	_, second, err := svc.IssueEmailVerification(ctx, registered.User.ID)
	if err != nil {
		t.Fatalf("second IssueEmailVerification() = %v", err)
	}

	if err := svc.VerifyEmail(ctx, registered.User.ID, first); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("VerifyEmail() with the older link = %v, want auth.ErrInvalidOneTimeToken", err)
	}
	if err := svc.VerifyEmail(ctx, registered.User.ID, second); err != nil {
		t.Errorf("VerifyEmail() with the newer link = %v", err)
	}

	me, err := svc.Me(ctx, registered.User.ID)
	if err != nil || !me.EmailVerified() {
		t.Errorf("Me() = %+v, %v, want a verified address", me, err)
	}
	if _, _, err := svc.IssueEmailVerification(ctx, registered.User.ID); !errors.Is(err, account.ErrEmailAlreadyVerified) {
		t.Errorf("IssueEmailVerification() for a verified address = %v, want ErrEmailAlreadyVerified", err)
	}
	if _, _, err := svc.IssueEmailVerification(ctx, registered.User.ID+1000); !errors.Is(err, user.ErrNotFound) {
		t.Errorf("IssueEmailVerification() for nobody = %v, want user.ErrNotFound", err)
	}
}

// The rule of the verified routes reads the signed-in user through the
// cache. Verifying drops the cached copy, so the route opens at once, for
// the access token the account already has.
func TestVerifyingAnAddressForgetsTheCachedUser(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	cache := redis.NewCache[user.User](redistest.New(t), slog.New(slog.DiscardHandler), redistest.Prefix(t), time.Minute)
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, account.WithUserCache(cache))
	ctx := t.Context()

	registered, err := svc.Register(ctx, "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	userID := registered.User.ID

	// Cached while it is not verified.
	if err := svc.RequireVerifiedEmail(ctx, userID); !errors.Is(err, account.ErrEmailNotVerified) {
		t.Fatalf("RequireVerifiedEmail() before the link is followed = %v, want ErrEmailNotVerified", err)
	}
	_, verification, err := svc.IssueEmailVerification(ctx, userID)
	if err != nil {
		t.Fatalf("IssueEmailVerification() = %v", err)
	}
	if err := svc.VerifyEmail(ctx, userID, verification); err != nil {
		t.Fatalf("VerifyEmail() = %v", err)
	}
	if err := svc.RequireVerifiedEmail(ctx, userID); err != nil {
		t.Errorf("RequireVerifiedEmail() after the link is followed = %v, want nil: the cached copy was not dropped", err)
	}
}

// A sign-in that proved the old password while a reset was replacing it
// gets no session: it reads the password again behind the reset, and the
// caller a reset exists to remove stays out.
func TestASignInDuringAResetDoesNotOutliveIt(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	users, sessions := user.NewRepository(pool), session.NewRepository(pool)
	svc := account.NewService(store.New(pool), users, sessions, token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
	ctx := t.Context()

	registered, err := svc.Register(ctx, "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	userID := registered.User.ID

	// What a reset writes, held open before its commit.
	written, commit := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(commit) })
	defer release()
	reset := make(chan error, 1)
	go func() {
		reset <- postgres.Transact(ctx, pool, func(ctx context.Context) error {
			if err := users.SetPassword(ctx, userID, "the-hash-of-a-new-password"); err != nil {
				return err
			}
			if err := sessions.RevokeUser(ctx, userID); err != nil {
				return err
			}
			close(written)
			<-commit
			return nil
		})
	}()
	select {
	case <-written:
	case err := <-reset:
		t.Fatalf("the reset ended before it wrote: %v", err)
	}

	// The old password is still the committed one: the sign-in verifies it.
	signedIn := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, "ada@example.com", "correct horse", "")
		signedIn <- err
	}()
	select {
	case err := <-signedIn:
		t.Fatalf("Login() returned %v while the reset was open, want it to wait for it", err)
	case <-time.After(time.Second):
	}

	release()
	if err := <-reset; err != nil {
		t.Fatalf("the reset = %v", err)
	}
	if err := <-signedIn; !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() with the password the reset replaced = %v, want ErrInvalidCredentials", err)
	}
	if left, err := svc.Sessions(ctx, userID, ""); err != nil || len(left) != 0 {
		t.Errorf("Sessions() = %+v, %v, want none: the reset signed everyone out", left, err)
	}
}

// Passwords guessed from many addresses stay under the limit per client
// address. The account is slowed instead: after the free attempts even the
// right password is refused, with the same answer as a wrong one, until the
// wait is over.
func TestLoginSlowsAnAccountAfterFailedSignIns(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	var (
		mu  sync.Mutex
		now = time.Now()
	)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}
	logins := throttle.New(pool, throttle.WithClock(clock))
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, account.WithLoginThrottle(logins))
	ctx := t.Context()

	if _, err := svc.Register(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Fatalf("Register() = %v", err)
	}

	for range throttle.FreeAttempts {
		// The email is counted as the account's however it is typed.
		if _, err := svc.Login(ctx, " ADA@example.com", "a wrong guess", ""); !errors.Is(err, account.ErrInvalidCredentials) {
			t.Fatalf("Login() with a wrong password = %v, want ErrInvalidCredentials", err)
		}
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Fatalf("Login() with the right password during the wait = %v, want ErrInvalidCredentials", err)
	}

	advance(throttle.Delay(throttle.FreeAttempts))
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); err != nil {
		t.Fatalf("Login() with the right password after the wait = %v", err)
	}

	// The success started the count over.
	for range throttle.FreeAttempts - 1 {
		if _, err := svc.Login(ctx, "ada@example.com", "a wrong guess", ""); !errors.Is(err, account.ErrInvalidCredentials) {
			t.Fatalf("Login() with a wrong password = %v, want ErrInvalidCredentials", err)
		}
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); err != nil {
		t.Errorf("Login() on the last free attempt = %v, want it to work", err)
	}
}

// Someone guesses at an account without pause. Its owner signs in from a
// client that signed in before, which is counted apart, and right after a
// reset, with the token of the link as the device token. Without either,
// the right password is refused like a wrong one.
func TestTheOwnerSignsInWhileSomeoneGuessesAtTheAccount(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	// A clock that stands still: the wait never ends by itself.
	started := time.Now()
	type signIn struct {
		result account.SignInResult
		known  bool
	}
	var heard []signIn
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0,
		account.WithLoginThrottle(throttle.New(pool, throttle.WithClock(func() time.Time { return started }))),
		account.WithOnSignIn(func(result account.SignInResult, known bool) { heard = append(heard, signIn{result, known}) }),
	)
	ctx := t.Context()
	guess := func() {
		t.Helper()
		for range throttle.FreeAttempts + 1 {
			if _, err := svc.Login(ctx, "ada@example.com", "a wrong guess", ""); !errors.Is(err, account.ErrInvalidCredentials) {
				t.Fatalf("Login() with a wrong password = %v, want ErrInvalidCredentials", err)
			}
		}
	}

	registered, err := svc.Register(ctx, "ada@example.com", "correct horse")
	if err != nil || registered.DeviceToken == "" {
		t.Fatalf("Register() = %+v, %v, want a device token", registered, err)
	}
	guess()
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Fatalf("Login() of a client the account does not know, during the wait = %v, want ErrInvalidCredentials", err)
	}

	signedIn, err := svc.Login(ctx, "ada@example.com", "correct horse", registered.DeviceToken)
	if err != nil {
		t.Fatalf("Login() of a known client while someone guesses = %v, want the owner in", err)
	}
	if signedIn.DeviceToken != registered.DeviceToken {
		t.Errorf("Login() of a known client gave device token %q, want the one it presented", signedIn.DeviceToken)
	}
	// The owner's sign-in gave the guesser no attempts back.
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() of a stranger after the owner signed in = %v, want it still waiting", err)
	}
	// A device token is of one account: on another it counts as none.
	if _, err := svc.Register(ctx, "grace@example.com", "battery staple"); err != nil {
		t.Fatalf("Register() = %v", err)
	}
	other, err := svc.Login(ctx, "grace@example.com", "battery staple", registered.DeviceToken)
	if err != nil || other.DeviceToken == "" || other.DeviceToken == registered.DeviceToken {
		t.Errorf("Login() with the device token of another account = %+v, %v, want a sign-in with a token of its own", other, err)
	}

	want := []signIn{
		{account.SignInRefused, false}, {account.SignInRefused, false}, {account.SignInRefused, false}, {account.SignInRefused, false}, {account.SignInRefused, false},
		{account.SignInSlowed, false}, {account.SignInSlowed, false},
		{account.SignInAccepted, true},
		{account.SignInSlowed, false},
		{account.SignInAccepted, false},
	}
	if !slices.Equal(heard, want) {
		t.Errorf("the sign-ins heard = %v, want %v", heard, want)
	}

	// The owner forgot the password. The reset forgets the device and
	// gives the free attempts back, which the guesser takes at once.
	_, reset, err := svc.IssuePasswordReset(ctx, "ada@example.com")
	if err != nil {
		t.Fatalf("IssuePasswordReset() = %v", err)
	}
	if err := svc.ResetPassword(ctx, reset, "a new passphrase"); err != nil {
		t.Fatalf("ResetPassword() = %v", err)
	}
	guess()
	if _, err := svc.Login(ctx, "ada@example.com", "a new passphrase", registered.DeviceToken); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() with a device token from before the reset = %v, want it counted with the strangers", err)
	}
	recovered, err := svc.Login(ctx, "ada@example.com", "a new passphrase", reset)
	if err != nil {
		t.Fatalf("Login() right after the reset, with the token of its link = %v, want the owner in", err)
	}
	if recovered.DeviceToken != reset {
		t.Errorf("Login() after the reset gave device token %q, want the one it presented", recovered.DeviceToken)
	}
}

// An owner who resets the password does not sit through the wait that
// someone's guesses left on the account.
func TestAPasswordResetEndsTheWait(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	// A clock that stands still: the wait never ends by itself.
	started := time.Now()
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, account.WithLoginThrottle(throttle.New(pool, throttle.WithClock(func() time.Time { return started }))))
	ctx := t.Context()

	if _, err := svc.Register(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Fatalf("Register() = %v", err)
	}
	for range throttle.FreeAttempts {
		_, _ = svc.Login(ctx, "ada@example.com", "a wrong guess", "")
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Fatalf("Login() during the wait = %v, want ErrInvalidCredentials", err)
	}

	_, reset, err := svc.IssuePasswordReset(ctx, "ada@example.com")
	if err != nil {
		t.Fatalf("IssuePasswordReset() = %v", err)
	}
	if err := svc.ResetPassword(ctx, reset, "a new passphrase"); err != nil {
		t.Fatalf("ResetPassword() = %v", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "a new passphrase", ""); err != nil {
		t.Errorf("Login() after the reset = %v, want the owner in at once", err)
	}
}

// newAccount is a service on a database of its own, with one account
// registered.
func newAccount(t *testing.T, opts ...account.Option) (*account.Service, *pgxpool.Pool, *account.Session) {
	t.Helper()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, opts...)
	registered, err := svc.Register(t.Context(), "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	return svc, pool, registered
}

// sessionOf is the session an access token names.
func sessionOf(t *testing.T, access string) string {
	t.Helper()
	claims, err := auth.MustNewJWT[int64](strings.Repeat("s", 32)).Parse(access)
	if err != nil || claims.Session == "" {
		t.Fatalf("Parse() = %+v, %v, want an access token that names its session", claims, err)
	}
	return claims.Session
}

// A stolen access token does not change the password: the current one is
// asked for. The change signs every other device out and tells the owner.
func TestChangePasswordAsksForTheCurrentOneAndSignsTheOthersOut(t *testing.T) {
	t.Parallel()
	svc, pool, here := newAccount(t)
	ctx := t.Context()
	userID, current := here.User.ID, sessionOf(t, here.Tokens.AccessToken)

	elsewhere, err := svc.Login(ctx, "ada@example.com", "correct horse", "")
	if err != nil {
		t.Fatalf("Login() = %v", err)
	}

	if err := svc.ChangePassword(ctx, userID, current, "a wrong guess", "a new passphrase"); !errors.Is(err, account.ErrWrongPassword) {
		t.Errorf("ChangePassword() with a wrong current password = %v, want ErrWrongPassword", err)
	}
	if err := svc.ChangePassword(ctx, userID, "", "correct horse", "a new passphrase"); !errors.Is(err, account.ErrCurrentSessionUnknown) {
		t.Errorf("ChangePassword() from a token that names no session = %v, want ErrCurrentSessionUnknown", err)
	}
	if err := svc.ChangePassword(ctx, userID, current, "correct horse", "short"); !errors.Is(err, password.ErrTooShort) {
		t.Errorf("ChangePassword() to a password the policy rejects = %v, want password.ErrTooShort", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); err != nil {
		t.Fatalf("Login() after the refused changes = %v, want the password unchanged", err)
	}

	if err := svc.ChangePassword(ctx, userID, current, "correct horse", "a new passphrase"); err != nil {
		t.Fatalf("ChangePassword() = %v", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() with the old password = %v, want ErrInvalidCredentials", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "a new passphrase", ""); err != nil {
		t.Errorf("Login() with the new password = %v", err)
	}
	if _, err := svc.Refresh(ctx, elsewhere.Tokens.RefreshToken); !errors.Is(err, auth.ErrInvalidRefreshToken) {
		t.Errorf("Refresh() on another device = %v, want auth.ErrInvalidRefreshToken", err)
	}
	if _, err := svc.Refresh(ctx, here.Tokens.RefreshToken); err != nil {
		t.Errorf("Refresh() on the device that changed the password = %v, want it still signed in", err)
	}

	changed := eventstest.Published[account.PasswordChanged](t, pool, account.EventPasswordChanged)
	if len(changed) != 1 || changed[0].Data.UserID != userID || !changed[0].Data.SignedIn || changed[0].Data.Email != "ada@example.com" {
		t.Errorf("published %+v, want one password change by the signed-in owner, with the address to tell", changed)
	}
}

// The session of the request ended between the token and the change: the
// change is refused whole, or it would sign the caller out with the others
// and leave a password the owner may not have meant to keep.
func TestChangePasswordFromAnEndedSessionChangesNothing(t *testing.T) {
	t.Parallel()
	svc, pool, here := newAccount(t)
	ctx := t.Context()
	userID, current := here.User.ID, sessionOf(t, here.Tokens.AccessToken)

	if err := svc.EndSession(ctx, userID, current); err != nil {
		t.Fatalf("EndSession() = %v", err)
	}
	if err := svc.ChangePassword(ctx, userID, current, "correct horse", "a new passphrase"); !errors.Is(err, account.ErrCurrentSessionUnknown) {
		t.Fatalf("ChangePassword() from a session that ended = %v, want ErrCurrentSessionUnknown", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); err != nil {
		t.Errorf("Login() with the password from before = %v, want it unchanged", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "a new passphrase", ""); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() with the refused password = %v, want ErrInvalidCredentials", err)
	}
	if changed := eventstest.Published[account.PasswordChanged](t, pool, account.EventPasswordChanged); len(changed) != 0 {
		t.Errorf("published %+v, want no notice of a change that did not happen", changed)
	}
}

// clock is a time a test moves, for what an account may ask again only
// after a while.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// The guesses of the current password are slowed as failed sign-ins are: a
// stolen token tries passwords no faster than a stranger. They have a count
// of their own, so they do not slow the sign-ins, and the guesses of
// strangers at the account do not stop its owner from changing a password.
func TestTheCurrentPasswordIsGuessedNoFasterThanASignIn(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	// A clock that stands still: the wait never ends by itself.
	started := time.Now()
	logins := throttle.New(pool, throttle.WithClock(func() time.Time { return started }))
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, account.WithLoginThrottle(logins))
	ctx := t.Context()

	registered, err := svc.Register(ctx, "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	userID, current := registered.User.ID, sessionOf(t, registered.Tokens.AccessToken)

	for range throttle.FreeAttempts {
		if err := svc.RequestEmailChange(ctx, userID, "a wrong guess", "ada@new.example.com"); !errors.Is(err, account.ErrWrongPassword) {
			t.Fatalf("RequestEmailChange() with a wrong password = %v, want ErrWrongPassword", err)
		}
	}
	if err := svc.ChangePassword(ctx, userID, current, "correct horse", "a new passphrase"); !errors.Is(err, account.ErrWrongPassword) {
		t.Errorf("ChangePassword() with the right password during the wait = %v, want ErrWrongPassword", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); err != nil {
		t.Errorf("Login() while the password checks wait = %v, want the sign-ins counted apart", err)
	}

	// The other way round, on another account: someone guesses at its
	// sign-in, and the owner, who is signed in, still changes the password.
	grace, err := svc.Register(ctx, "grace@example.com", "battery staple")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	for range throttle.FreeAttempts + 1 {
		_, _ = svc.Login(ctx, "grace@example.com", "a wrong guess", "")
	}
	if err := svc.ChangePassword(ctx, grace.User.ID, sessionOf(t, grace.Tokens.AccessToken), "battery staple", "a new passphrase"); err != nil {
		t.Errorf("ChangePassword() while someone guesses at the sign-in = %v, want the owner not slowed by it", err)
	}
	// Changing it gave the guesser no attempts back, and forgot the clients
	// the account knew: whoever had the old password may hold one.
	if _, err := svc.Login(ctx, "grace@example.com", "a new passphrase", grace.DeviceToken); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() with a device token from before the change of password = %v, want it counted with the strangers, who wait", err)
	}
}

// The clients an account knew follow it to its new address. Nothing stays
// under the old one: whoever registers it next owes nothing to a device
// token of the account that left.
func TestTheKnownClientsFollowAnAccountToItsNewAddress(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	// A clock that stands still: the wait never ends by itself.
	started := time.Now()
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0,
		account.WithLoginThrottle(throttle.New(pool, throttle.WithClock(func() time.Time { return started }))))
	ctx := t.Context()
	guessAt := func(email string) {
		t.Helper()
		for range throttle.FreeAttempts + 1 {
			if _, err := svc.Login(ctx, email, "a wrong guess", ""); !errors.Is(err, account.ErrInvalidCredentials) {
				t.Fatalf("Login() with a wrong password = %v, want ErrInvalidCredentials", err)
			}
		}
	}

	ada, err := svc.Register(ctx, "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	if err := svc.RequestEmailChange(ctx, ada.User.ID, "correct horse", "ada@new.example.com"); err != nil {
		t.Fatalf("RequestEmailChange() = %v", err)
	}
	_, change, err := svc.IssueEmailChange(ctx, ada.User.ID)
	if err != nil {
		t.Fatalf("IssueEmailChange() = %v", err)
	}
	if err := svc.ConfirmEmailChange(ctx, ada.User.ID, change); err != nil {
		t.Fatalf("ConfirmEmailChange() = %v", err)
	}

	guessAt("ada@new.example.com")
	if _, err := svc.Login(ctx, "ada@new.example.com", "correct horse", ada.DeviceToken); err != nil {
		t.Errorf("Login() at the new address with the device token from before the change = %v, want the client still known", err)
	}

	// Someone else registers the address that became free.
	if _, err := svc.Register(ctx, "ada@example.com", "battery staple"); err != nil {
		t.Fatalf("Register() of the freed address = %v", err)
	}
	guessAt("ada@example.com")
	if _, err := svc.Login(ctx, "ada@example.com", "battery staple", ada.DeviceToken); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() to the new account with a device token of the one that left = %v, want it counted with the strangers, who wait", err)
	}
}

// The address changes when the link mailed to the new one is followed by
// the signed-in account, and only for the address the account still waits
// on.
func TestAnEmailChangeIsConfirmedByTheLinkMailedToTheNewAddress(t *testing.T) {
	t.Parallel()
	later := newClock()
	svc, pool, registered := newAccount(t, account.WithClock(later.Now))
	ctx := t.Context()
	userID := registered.User.ID

	other, err := svc.Register(ctx, "grace@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}

	if err := svc.RequestEmailChange(ctx, userID, "a wrong guess", "ada@new.example.com"); !errors.Is(err, account.ErrWrongPassword) {
		t.Errorf("RequestEmailChange() with a wrong password = %v, want ErrWrongPassword", err)
	}
	if err := svc.RequestEmailChange(ctx, userID, "correct horse", "Grace@example.com"); !errors.Is(err, user.ErrEmailTaken) {
		t.Errorf("RequestEmailChange() to the address of another account = %v, want user.ErrEmailTaken", err)
	}
	if _, _, err := svc.IssueEmailChange(ctx, userID); !errors.Is(err, account.ErrNoEmailChange) {
		t.Errorf("IssueEmailChange() with no change waiting = %v, want ErrNoEmailChange", err)
	}

	// A reset asked for while the account still has its old address.
	_, reset, err := svc.IssuePasswordReset(ctx, "ada@example.com")
	if err != nil {
		t.Fatalf("IssuePasswordReset() = %v", err)
	}

	if err := svc.RequestEmailChange(ctx, userID, "correct horse", "first@example.com"); err != nil {
		t.Fatalf("RequestEmailChange() = %v", err)
	}
	if jobs := queuetest.Enqueued[account.EmailChangeJob](t, pool, account.KindEmailChange.Name); len(jobs) != 1 || jobs[0].UserID != userID {
		t.Fatalf("enqueued %+v, want the job that mails the link", jobs)
	}
	waiting, first, err := svc.IssueEmailChange(ctx, userID)
	if err != nil || waiting.PendingEmail != "first@example.com" || waiting.Email != "ada@example.com" {
		t.Fatalf("IssueEmailChange() = %+v, %v, want the account still at its address, waiting on the new one", waiting, err)
	}

	// Each request mails an address that is not the account's: a second
	// one right away is refused, and the first still stands.
	if err := svc.RequestEmailChange(ctx, userID, "correct horse", "Ada@New.example.com"); !errors.Is(err, account.ErrEmailChangeTooSoon) {
		t.Fatalf("RequestEmailChange() a moment after another = %v, want ErrEmailChangeTooSoon", err)
	}
	if still, err := svc.Me(ctx, userID); err != nil || still.PendingEmail != "first@example.com" {
		t.Fatalf("Me() = %+v, %v, want the account still waiting on the first address", still, err)
	}
	if jobs := queuetest.Enqueued[account.EmailChangeJob](t, pool, account.KindEmailChange.Name); len(jobs) != 1 {
		t.Fatalf("enqueued %+v, want no second mail", jobs)
	}

	// Later the account asks for another address: the link mailed to the
	// first confirms nothing, though it was never used.
	later.Advance(10 * time.Minute)
	if err := svc.RequestEmailChange(ctx, userID, "correct horse", "Ada@New.example.com"); err != nil {
		t.Fatalf("RequestEmailChange() = %v", err)
	}
	_, second, err := svc.IssueEmailChange(ctx, userID)
	if err != nil {
		t.Fatalf("IssueEmailChange() = %v", err)
	}
	if err := svc.ConfirmEmailChange(ctx, userID, first); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("ConfirmEmailChange() with the link of the address asked for before = %v, want auth.ErrInvalidOneTimeToken", err)
	}
	if err := svc.ConfirmEmailChange(ctx, other.User.ID, second); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("ConfirmEmailChange() by another account = %v, want auth.ErrInvalidOneTimeToken", err)
	}

	// Another account waits on the same address, which nobody has yet. The
	// link mailed for this account does not change that one, and is still
	// this account's to use after the try.
	if err := svc.RequestEmailChange(ctx, other.User.ID, "correct horse", "ada@new.example.com"); err != nil {
		t.Fatalf("RequestEmailChange() by another account, to the same address = %v", err)
	}
	if err := svc.ConfirmEmailChange(ctx, other.User.ID, second); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("ConfirmEmailChange() by another account that waits on the same address = %v, want auth.ErrInvalidOneTimeToken", err)
	}
	if grace, err := svc.Me(ctx, other.User.ID); err != nil || grace.Email != "grace@example.com" {
		t.Errorf("Me() of the other account = %+v, %v, want its address unchanged", grace, err)
	}

	if err := svc.ConfirmEmailChange(ctx, userID, second); err != nil {
		t.Fatalf("ConfirmEmailChange() = %v", err)
	}
	changed, err := svc.Me(ctx, userID)
	if err != nil || changed.Email != "ada@new.example.com" || changed.PendingEmail != "" || !changed.EmailVerified() {
		t.Errorf("Me() = %+v, %v, want the new address, verified, with none waiting", changed, err)
	}
	if _, err := svc.Login(ctx, "ada@new.example.com", "correct horse", ""); err != nil {
		t.Errorf("Login() with the new address = %v", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse", ""); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() with the old address = %v, want ErrInvalidCredentials", err)
	}
	if err := svc.ConfirmEmailChange(ctx, userID, second); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("ConfirmEmailChange() with a used link = %v, want auth.ErrInvalidOneTimeToken", err)
	}

	// The old mailbox no longer resets the password.
	if err := svc.ResetPassword(ctx, reset, "a new passphrase"); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("ResetPassword() with a link mailed to the old address = %v, want auth.ErrInvalidOneTimeToken", err)
	}
	if _, _, err := svc.IssuePasswordReset(ctx, "ada@example.com"); !errors.Is(err, user.ErrNotFound) {
		t.Errorf("IssuePasswordReset() for the old address = %v, want user.ErrNotFound", err)
	}

	events := eventstest.Published[account.EmailChanged](t, pool, account.EventEmailChanged)
	if len(events) != 1 || events[0].Data.UserID != userID || events[0].Data.OldEmail != "ada@example.com" || events[0].Data.NewEmail != "ada@new.example.com" {
		t.Errorf("published %+v, want one change from ada@example.com to ada@new.example.com", events)
	}
}

// A reset is being mailed to an address while the account changes to
// another: the link must not go to the mailbox the account is leaving.
func TestNoResetLinkForAnAddressTheAccountIsLeaving(t *testing.T) {
	t.Parallel()
	svc, pool, registered := newAccount(t)
	ctx := t.Context()
	userID := registered.User.ID
	users := user.NewRepository(pool)

	if err := svc.RequestEmailChange(ctx, userID, "correct horse", "ada@new.example.com"); err != nil {
		t.Fatalf("RequestEmailChange() = %v", err)
	}

	// The change is written and not yet committed.
	written, commit, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	// Also when the test ends early: the transaction is not left open.
	release := sync.OnceFunc(func() { close(commit) })
	defer release()
	go func() {
		done <- store.New(pool).WithTx(ctx, func(ctx context.Context) error {
			applied, err := users.ApplyPendingEmail(ctx, userID, "ada@new.example.com")
			if err != nil || !applied {
				return errors.Join(errors.New("the change was not applied"), err)
			}
			close(written)
			<-commit
			return nil
		})
	}()
	select {
	case <-written:
	case err := <-done:
		t.Fatalf("the transaction that changes the address = %v", err)
	}

	// The job still finds the account under its old address, and has to
	// wait for the change to know whether the link may go there. It is
	// given time to get that far; if it does not, it finds no account at
	// all, and the test passes without having tried the wait.
	issued := make(chan error, 1)
	go func() {
		_, _, err := svc.IssuePasswordReset(ctx, "ada@example.com")
		issued <- err
	}()
	select {
	case err := <-issued:
		t.Fatalf("IssuePasswordReset() during the change = %v, want it to wait for the change", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("the transaction that changes the address = %v", err)
	}
	if err := <-issued; !errors.Is(err, user.ErrNotFound) {
		t.Errorf("IssuePasswordReset() for the address the account left = %v, want user.ErrNotFound", err)
	}
}

// Whoever asked for a change of address with the old password does not
// get to confirm it after the password changed.
func TestAChangeOfPasswordDropsAPendingEmailChange(t *testing.T) {
	t.Parallel()
	later := newClock()
	svc, _, registered := newAccount(t, account.WithClock(later.Now))
	ctx := t.Context()
	userID := registered.User.ID

	issue := func() string {
		t.Helper()
		later.Advance(10 * time.Minute)
		if err := svc.RequestEmailChange(ctx, userID, "correct horse", "mallory@example.com"); err != nil {
			t.Fatalf("RequestEmailChange() = %v", err)
		}
		_, change, err := svc.IssueEmailChange(ctx, userID)
		if err != nil {
			t.Fatalf("IssueEmailChange() = %v", err)
		}
		return change
	}

	change := issue()
	_, reset, err := svc.IssuePasswordReset(ctx, "ada@example.com")
	if err != nil {
		t.Fatalf("IssuePasswordReset() = %v", err)
	}
	if err := svc.ResetPassword(ctx, reset, "correct horse"); err != nil {
		t.Fatalf("ResetPassword() = %v", err)
	}
	if err := svc.ConfirmEmailChange(ctx, userID, change); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("ConfirmEmailChange() after a reset = %v, want auth.ErrInvalidOneTimeToken", err)
	}

	// The reset signed every session out: this one is new.
	again, err := svc.Login(ctx, "ada@example.com", "correct horse", "")
	if err != nil {
		t.Fatalf("Login() = %v", err)
	}
	current := sessionOf(t, again.Tokens.AccessToken)
	change = issue()
	if err := svc.ChangePassword(ctx, userID, current, "correct horse", "a new passphrase"); err != nil {
		t.Fatalf("ChangePassword() = %v", err)
	}
	if err := svc.ConfirmEmailChange(ctx, userID, change); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("ConfirmEmailChange() after a change of password = %v, want auth.ErrInvalidOneTimeToken", err)
	}
	if after, err := svc.Me(ctx, userID); err != nil || after.Email != "ada@example.com" || after.PendingEmail != "" {
		t.Errorf("Me() = %+v, %v, want the account at its address with no change waiting", after, err)
	}
}
