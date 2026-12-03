package account_test

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/auth/password"
	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/redis"
	"github.com/imlargo/medusa/redis/redistest"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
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
	return account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), tokens, time.Minute, time.Hour, 0), tokens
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

	loggedIn, err := svc.Login(ctx, "ada@example.com", "correct horse")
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
		if _, err := svc.Login(ctx, creds[0], creds[1]); !errors.Is(err, account.ErrInvalidCredentials) {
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
	svc := account.NewService(store.New(nil), user.NewRepository(nil), session.NewRepository(nil), token.NewRepository(nil), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)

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
	svc := account.NewService(store.New(pool), users, session.NewRepository(pool), token.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
	ctx := t.Context()

	legacy, err := bcrypt.GenerateFromPassword([]byte("an old password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	created, err := users.Create(ctx, "old@example.com", string(legacy))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Login(ctx, "old@example.com", "an old password"); err != nil {
		t.Fatalf("Login() with a bcrypt hash = %v, want it to sign in", err)
	}

	stored, err := users.Get(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored.Password, "$argon2id$") {
		t.Errorf("stored hash = %q, want it replaced with argon2id", stored.Password[:10])
	}
	if _, err := svc.Login(ctx, "old@example.com", "an old password"); err != nil {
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
	svc := account.NewService(shared, users, session.NewRepository(pool), token.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, account.WithUserCache(cache))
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
		if _, err := svc.Login(ctx, "cached@example.com", "an old password"); err != nil {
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

	if _, err := svc.Login(ctx, "cached@example.com", "an old password"); err != nil {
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
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse"); err != nil {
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
	laptop, err := svc.Login(session.WithUserAgent(ctx, "laptop"), "ada@example.com", "correct horse")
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
	again, err := svc.Login(ctx, "ada@example.com", "correct horse")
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

	if err := svc.VerifyEmail(ctx, first); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("VerifyEmail() with the older link = %v, want auth.ErrInvalidOneTimeToken", err)
	}
	if err := svc.VerifyEmail(ctx, second); err != nil {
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
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, account.WithUserCache(cache))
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
	if err := svc.VerifyEmail(ctx, verification); err != nil {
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
	svc := account.NewService(store.New(pool), users, sessions, token.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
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
		_, err := svc.Login(ctx, "ada@example.com", "correct horse")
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
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, account.WithLoginThrottle(logins))
	ctx := t.Context()

	if _, err := svc.Register(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Fatalf("Register() = %v", err)
	}

	for range throttle.FreeAttempts {
		// The email is counted as the account's however it is typed.
		if _, err := svc.Login(ctx, " ADA@example.com", "a wrong guess"); !errors.Is(err, account.ErrInvalidCredentials) {
			t.Fatalf("Login() with a wrong password = %v, want ErrInvalidCredentials", err)
		}
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse"); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Fatalf("Login() with the right password during the wait = %v, want ErrInvalidCredentials", err)
	}

	advance(throttle.Delay(throttle.FreeAttempts))
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Fatalf("Login() with the right password after the wait = %v", err)
	}

	// The success started the count over.
	for range throttle.FreeAttempts - 1 {
		if _, err := svc.Login(ctx, "ada@example.com", "a wrong guess"); !errors.Is(err, account.ErrInvalidCredentials) {
			t.Fatalf("Login() with a wrong password = %v, want ErrInvalidCredentials", err)
		}
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Errorf("Login() on the last free attempt = %v, want it to work", err)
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
	svc := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0, account.WithLoginThrottle(throttle.New(pool, throttle.WithClock(func() time.Time { return started }))))
	ctx := t.Context()

	if _, err := svc.Register(ctx, "ada@example.com", "correct horse"); err != nil {
		t.Fatalf("Register() = %v", err)
	}
	for range throttle.FreeAttempts {
		_, _ = svc.Login(ctx, "ada@example.com", "a wrong guess")
	}
	if _, err := svc.Login(ctx, "ada@example.com", "correct horse"); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Fatalf("Login() during the wait = %v, want ErrInvalidCredentials", err)
	}

	_, reset, err := svc.IssuePasswordReset(ctx, "ada@example.com")
	if err != nil {
		t.Fatalf("IssuePasswordReset() = %v", err)
	}
	if err := svc.ResetPassword(ctx, reset, "a new passphrase"); err != nil {
		t.Fatalf("ResetPassword() = %v", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "a new passphrase"); err != nil {
		t.Errorf("Login() after the reset = %v, want the owner in at once", err)
	}
}
