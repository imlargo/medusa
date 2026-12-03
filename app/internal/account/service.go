// Package account is how people get into the API: registration, password
// login and the signed-in user's own account.
package account

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/auth/password"
	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/redis"

	"github.com/imlargo/medusa/app/internal/identity"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/throttle"
	"github.com/imlargo/medusa/app/internal/token"
	"github.com/imlargo/medusa/app/internal/user"
)

const (
	// PasswordResetTTL is how long the link of a password reset works.
	PasswordResetTTL = 30 * time.Minute

	// passwordResetInterval is how often one address can be sent a reset.
	// Asking again inside it sends nothing, so the endpoint cannot be used
	// to fill someone's inbox, or to keep voiding the link its owner was
	// just sent.
	passwordResetInterval = 5 * time.Minute

	// purposePasswordReset is what a reset token is for. A token of another
	// purpose in the same table resets no password.
	purposePasswordReset = "password.reset"

	// EmailVerificationTTL is how long the link that verifies an address
	// works. Longer than a reset: it opens nothing, and a new account may
	// read its mail the next day.
	EmailVerificationTTL = 24 * time.Hour

	// emailVerificationInterval is how often an account can have the
	// verification sent again.
	emailVerificationInterval = 5 * time.Minute

	// purposeEmailVerification is what a verification token is for.
	purposeEmailVerification = "email.verify"

	// EmailChangeTTL is how long the link that confirms a new address
	// works. The link alone changes nothing: confirming also takes a
	// session of the account.
	EmailChangeTTL = time.Hour

	// emailChangeInterval is the least time between two requests of an
	// account to change its address. Each mails an address that is not the
	// account's, so without it an account is a way to write to anyone.
	emailChangeInterval = 5 * time.Minute

	// purposeEmailChange starts what the token of a change of address is
	// for. The address follows it: see emailChanges.
	purposeEmailChange = "email.change"
)

// Session is what a successful registration or login returns.
type Session struct {
	User   user.User `json:"user"`
	Tokens Tokens    `json:"tokens"`

	// DeviceToken makes this client known to the account: sent with the
	// next password sign-in, it has the sign-in counted apart from the
	// failed ones of everyone else. Empty when sign-ins are not counted,
	// and after a sign-in at an identity provider.
	DeviceToken string `json:"device_token,omitempty" doc:"Keep it on this device and send it with the next password sign-in to this account. It is not a credential: it only keeps the failed sign-ins of others from slowing this device down."`
}

// SignInResult is how a password sign-in ended.
type SignInResult string

const (
	// SignInAccepted: the password was right.
	SignInAccepted SignInResult = "accepted"
	// SignInRefused: the email or the password was wrong.
	SignInRefused SignInResult = "refused"
	// SignInSlowed: no password was tried, because the account, or the
	// client for a known one, is waiting after too many failures.
	SignInSlowed SignInResult = "slowed"
	// SignInFailed: the sign-in ended with an error that is the server's.
	SignInFailed SignInResult = "failed"
)

// Tokens are the signed credentials of a session.
type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// Service registers and signs in accounts.
type Service struct {
	store      *store.Store
	users      *user.Repository
	sessions   *session.Repository
	oneTime    *token.Repository
	identities *identity.Repository
	resets     *auth.OneTimeTokens
	verifies   *auth.OneTimeTokens
	passwords  *password.Hasher
	tokens     *auth.JWT[int64]
	refresher  *auth.Refresher
	accessTTL  time.Duration

	// userCache holds the signed-in user Me answers with. nil without Redis.
	userCache *redis.Cache[user.User]

	// logins slows the sign-ins of an account after several failed. nil
	// counts nothing.
	logins *throttle.Throttle

	// onSignIn hears how each password sign-in ended. nil hears nothing.
	onSignIn func(result SignInResult, knownClient bool)

	// now is the clock that spaces what an account may ask for again.
	now func() time.Time
}

// Option configures a Service.
type Option func(*Service)

// WithUserCache makes Me answer from cache: it is what a client asks first
// on every page. The password's hash is never in the cached copy, since User
// does not serialize it.
func WithUserCache(cache *redis.Cache[user.User]) Option {
	return func(s *Service) { s.userCache = cache }
}

// WithLoginThrottle makes Login count the failed sign-ins of each account
// and slow the next ones down, wherever they come from. The rate limiter
// counts per client address, which passwords tried from many addresses stay
// under.
func WithLoginThrottle(logins *throttle.Throttle) Option {
	return func(s *Service) { s.logins = logins }
}

// WithOnSignIn calls fn with how each password sign-in ended, and whether
// it came from a client the account knew: what a metric of refused and
// slowed sign-ins counts. fn gets no address and runs in the request, so
// it returns at once.
func WithOnSignIn(fn func(result SignInResult, knownClient bool)) Option {
	return func(s *Service) { s.onSignIn = fn }
}

// WithClock replaces the clock that spaces the mails an account or an
// address can ask for (a reset, a verification, a change of address), which
// is time.Now. For tests that ask twice.
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// NewService signs access tokens with tokens, valid for accessTTL, and
// issues refresh tokens valid for refreshTTL. A refresh token is an opaque
// value kept in the store, not a signed token: it cannot be used as an
// access token, and it can be revoked.
//
// reuseGrace is how long after its first use a refresh token is still
// accepted, for clients that refresh from several requests at once. Zero
// treats every second use as a stolen token.
//
// oneTime keeps the tokens of the links the account mails, such as a
// password reset. identities keeps the provider accounts that sign in to
// each user.
func NewService(store *store.Store, users *user.Repository, sessions *session.Repository, oneTime *token.Repository, identities *identity.Repository, tokens *auth.JWT[int64], accessTTL, refreshTTL, reuseGrace time.Duration, opts ...Option) *Service {
	s := &Service{
		store:      store,
		users:      users,
		sessions:   sessions,
		oneTime:    oneTime,
		identities: identities,
		resets:     auth.NewOneTimeTokens(oneTime, purposePasswordReset, PasswordResetTTL),
		verifies:   auth.NewOneTimeTokens(oneTime, purposeEmailVerification, EmailVerificationTTL),
		passwords:  password.New(),
		now:        time.Now,
		tokens:     tokens,
		refresher:  auth.NewRefresher(sessions, refreshTTL, auth.WithReuseGrace(reuseGrace)),
		accessTTL:  accessTTL,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Register creates an account and signs it in. A taken email is
// user.ErrEmailTaken; a password the policy rejects is password.ErrTooShort
// or password.ErrTooLong.
func (s *Service) Register(ctx context.Context, email, plain string) (*Session, error) {
	hash, err := s.hash(ctx, plain)
	if err != nil {
		return nil, err
	}

	// The unique email constraint decides, so two concurrent registrations of
	// the same email cannot both succeed. The event is part of the same
	// transaction: whoever reacts to a new account hears of every one that
	// exists and of none that does not.
	var (
		created *user.User
		device  string
	)
	err = s.store.WithTx(ctx, func(ctx context.Context) error {
		var txErr error
		if created, txErr = s.users.Create(ctx, email, hash); txErr != nil {
			return txErr
		}
		if s.logins != nil {
			// The address may have been another account's, which changed
			// it or was deleted: the clients that one knew are not this
			// one's. The client that chose the password is the first.
			if txErr = s.logins.Forget(ctx, created.Email); txErr != nil {
				return txErr
			}
			if device, txErr = s.logins.Remember(ctx, created.Email); txErr != nil {
				return txErr
			}
		}
		return s.store.Publish(ctx, EventRegistered, Registered{UserID: created.ID})
	})
	if err != nil {
		return nil, err
	}

	registered, err := s.sessionFor(ctx, created)
	if err != nil {
		return nil, err
	}
	registered.DeviceToken = device
	return registered, nil
}

// Login signs in the account with email and password, or answers
// ErrInvalidCredentials.
//
// An account that failed several sign-ins in a row waits before the next
// one, longer after each failure. A sign-in made during the wait gets the
// same ErrInvalidCredentials, right password or not: the answer does not
// say that the account is slowed, and no password is tried.
//
// device is the Session.DeviceToken the client kept from an earlier sign-in
// to the account, or empty. With it the sign-in is counted with that client
// alone, so someone who guesses at the account without pause slows the
// strangers down and not its owner. A token that is not the account's
// counts as none.
func (s *Service) Login(ctx context.Context, email, plain, device string) (*Session, error) {
	signedIn, turn, err := s.login(ctx, email, plain, device)
	if s.onSignIn != nil {
		result := SignInFailed
		switch {
		case err == nil:
			result = SignInAccepted
		case errors.Is(err, errSlowed):
			result = SignInSlowed
		case errors.Is(err, ErrInvalidCredentials):
			result = SignInRefused
		}
		s.onSignIn(result, turn.Known)
	}
	return signedIn, err
}

// login is Login, with the turn the sign-in was counted in.
func (s *Service) login(ctx context.Context, email, plain, device string) (*Session, throttle.Turn, error) {
	// Counted before the password is looked at, and under the email as it
	// was typed whether it has an account or not.
	counted := user.NormalizeEmail(email)
	var turn throttle.Turn
	if s.logins != nil {
		var err error
		turn, err = s.logins.Attempt(ctx, counted, device)
		if err != nil {
			return nil, turn, err
		}
		if !turn.Allowed {
			// The work of a comparison, as for an email with no account:
			// the time the answer takes does not say that the account is
			// waiting, or when the wait ends.
			_, _, _ = s.passwords.Verify(plain, "")
			return nil, turn, ErrInvalidCredentials.WithCause(errSlowed)
		}
	}

	found, err := s.users.GetByEmail(ctx, email)
	if errors.Is(err, user.ErrNotFound) {
		// Does the work of a comparison, so the time a sign-in takes does
		// not reveal which emails have accounts.
		_, _, _ = s.passwords.Verify(plain, "")
		return nil, turn, ErrInvalidCredentials
	}
	if err != nil {
		return nil, turn, err
	}

	ok, rehash, err := s.passwords.Verify(plain, found.Password)
	if err != nil {
		return nil, turn, ErrPasswordHashFailed.WithCause(err)
	}
	if !ok {
		return nil, turn, ErrInvalidCredentials
	}

	// proven is the hash the caller proved to know the password of.
	proven := found.Password
	if rehash {
		// The stored hash is from an older scheme or weaker parameters, and
		// this is the one moment the plain password is known. Failing to
		// upgrade it must not fail the sign-in: it is tried again next time.
		// It replaces the hash that was verified and no other: hashing takes
		// long, and a reset that finished meanwhile is not written over.
		if upgraded, hashErr := s.passwords.Hash(ctx, plain); hashErr == nil {
			if replaced, err := s.users.ReplacePassword(ctx, found.ID, found.Password, upgraded); err == nil && replaced {
				s.forgetUser(ctx, found.ID)
				proven = upgraded
			}
		}
	}

	// The password may have been replaced since it was read above, by a
	// reset that signs every session out. So the hash is read again, behind
	// any reset in progress, and the session is created in the transaction
	// that holds that read's lock: a reset that starts now waits for the
	// session to be committed, and then ends it with the others. The client
	// becomes known in the same transaction, so the reset forgets it too.
	var signedIn *Session
	err = s.store.WithTx(ctx, func(ctx context.Context) error {
		current, err := s.users.PasswordIs(ctx, found.ID, proven)
		if errors.Is(err, user.ErrNotFound) || (err == nil && !current) {
			// The account was deleted, or the caller proved a password that
			// is no longer the account's.
			return ErrInvalidCredentials
		}
		if err != nil {
			return err
		}
		if signedIn, err = s.sessionFor(ctx, found); err != nil {
			return err
		}
		if s.logins == nil {
			return nil
		}
		if err := s.logins.Succeeded(ctx, turn); err != nil {
			return err
		}
		if turn.Known {
			signedIn.DeviceToken = device
			return nil
		}
		// Under the address that was typed. A sign-in that waited here for
		// a change of address to commit leaves its client under the old
		// one: a stranger at the new address once, and forgotten when
		// someone registers the old.
		signedIn.DeviceToken, err = s.logins.Remember(ctx, counted)
		return err
	})
	if err != nil {
		return nil, turn, err
	}
	return signedIn, turn, nil
}

// errSlowed is the cause, for the log, of a sign-in refused because its
// account is waiting after too many failures.
var errSlowed = errors.New("account: too many failed sign-ins, the account is waiting")

// Refresh trades a refresh token for new tokens. The refresh token is
// replaced and stops working. One that is unknown, expired or already used
// is auth.ErrInvalidRefreshToken, and a used one also ends its session
// everywhere: it was copied.
func (s *Service) Refresh(ctx context.Context, refreshToken string) (*Tokens, error) {
	grant, err := s.refresher.Renew(ctx, refreshToken)
	if err != nil {
		return nil, err
	}

	userID, err := strconv.ParseInt(grant.Subject, 10, 64)
	if err != nil {
		return nil, ErrTokenIssueFailed.WithCause(err)
	}
	access, err := s.tokens.Sign(userID, time.Now().Add(s.accessTTL), auth.WithSession(grant.Session))
	if err != nil {
		return nil, ErrTokenIssueFailed.WithCause(err)
	}

	return &Tokens{AccessToken: access, RefreshToken: grant.RefreshToken}, nil
}

// Logout ends the session refreshToken belongs to. Its access token keeps
// working until it expires, which is why access tokens are short-lived.
func (s *Service) Logout(ctx context.Context, refreshToken string) error {
	return s.refresher.Revoke(ctx, refreshToken)
}

// RequestPasswordReset has a reset link mailed to email, if it is the
// address of an account. It answers the same either way and does the same
// work, so neither the answer nor the time it takes says which addresses
// have accounts: the lookup happens in the job, away from the request.
//
// An address is sent one link every five minutes; asking again sooner does
// nothing.
func (s *Service) RequestPasswordReset(ctx context.Context, email string) error {
	email = user.NormalizeEmail(email)
	slot := s.now().Truncate(passwordResetInterval).Unix()
	key := fmt.Sprintf("%s:%s:%d", KindPasswordReset.Name, email, slot)
	return s.store.Enqueue(ctx, KindPasswordReset, PasswordResetJob{Email: email}, queue.Unique(key))
}

// IssuePasswordReset returns the account with email and the token of a new
// reset link for it, and voids the link it was sent before. An address with
// no account is user.ErrNotFound.
func (s *Service) IssuePasswordReset(ctx context.Context, email string) (*user.User, string, error) {
	found, err := s.users.GetByEmail(ctx, email)
	if err != nil {
		return nil, "", err
	}
	subject := strconv.FormatInt(found.ID, 10)
	resetToken, err := s.resets.Issue(ctx, subject)
	if err != nil {
		return nil, "", err
	}

	// The address may have stopped being the account's since it was read:
	// a change of address voids the reset links of the account, and this
	// one was stored after that. Read behind a change in progress, the
	// account says whether the link may still go to this address.
	current, err := s.users.Settled(ctx, found.ID)
	if err != nil {
		// Also an account deleted meanwhile: its tokens went with it.
		return nil, "", err
	}
	if current.Email != found.Email {
		if err := s.resets.Void(ctx, subject); err != nil {
			return nil, "", err
		}
		return nil, "", user.ErrNotFound
	}
	return found, resetToken, nil
}

// ResetPassword sets the password of the account a reset link was mailed
// to, and signs it out everywhere: whoever knew the old password, or held a
// session of the account, is out. The address is verified by it. A token
// that is unknown, expired, used or replaced by a newer link is
// auth.ErrInvalidOneTimeToken; a password the policy rejects is the
// policy's error, and leaves the link usable.
//
// Access tokens already issued keep working until they expire, which is why
// they are short-lived.
func (s *Service) ResetPassword(ctx context.Context, resetToken, plain string) error {
	// Before the transaction: hashing takes long on purpose.
	hash, err := s.hash(ctx, plain)
	if err != nil {
		return err
	}

	// One transaction: the link is used up exactly when the password
	// changed, and the notice is published exactly when it did.
	return s.store.WithTx(ctx, func(ctx context.Context) error {
		subject, err := s.resets.Redeem(ctx, resetToken)
		if err != nil {
			return err
		}
		userID, err := strconv.ParseInt(subject, 10, 64)
		if err != nil {
			return fmt.Errorf("reset password: the token's subject is not a user ID: %w", err)
		}

		if err := s.users.SetPassword(ctx, userID, hash); err != nil {
			return err
		}
		if err := s.sessions.RevokeUser(ctx, userID); err != nil {
			return err
		}
		// Whoever knew the old password may have linked a provider account
		// of their own, which would keep signing in to this user. The owner
		// links theirs again; one whose email is the account's is linked by
		// its next sign-in.
		if err := s.identities.DeleteOfUser(ctx, userID); err != nil {
			return err
		}
		// A change of address asked for with the old password is not the
		// owner's to confirm any more.
		if err := s.users.SetPendingEmail(ctx, userID, ""); err != nil {
			return err
		}
		// Whoever followed the link reads the mailbox and now has the only
		// password: the address is theirs. A verification link that is
		// still out is left alone, since voiding it here would take the
		// account first and that token second, the other way round from
		// VerifyEmail.
		if err := s.users.MarkEmailVerified(ctx, userID); err != nil {
			return err
		}
		owner, err := s.users.Get(ctx, userID)
		if err != nil {
			return err
		}
		if s.logins != nil {
			// The owner proved the address is theirs: the wait someone's
			// guesses left on the account is not theirs to sit through.
			// The guesses may still be coming and take the free attempts
			// within seconds, so the token of the link becomes the device
			// token of the client that used it: its sign-in with the new
			// password is counted apart. Clients the account knew before
			// are forgotten with the old password.
			if err := s.logins.Recovered(ctx, owner.Email, resetToken); err != nil {
				return err
			}
		}
		s.forgetUser(ctx, userID)
		return s.store.Publish(ctx, EventPasswordChanged, PasswordChanged{UserID: userID, Email: owner.Email})
	})
}

// reauthenticate returns the account of a signed-in caller who also knows
// its password, or ErrWrongPassword. An access token alone does not change
// what takes the account over: it may have been stolen.
//
// The guesses are counted and slowed as failed sign-ins are, in a count of
// their own per account: a stolen token does not try passwords faster than
// a stranger, and the strangers' guesses do not slow the owner here.
func (s *Service) reauthenticate(ctx context.Context, userID int64, plain string) (*user.User, error) {
	found, err := s.users.Get(ctx, userID)
	if err != nil {
		return nil, err
	}

	var turn throttle.Turn
	if s.logins != nil {
		// A count of its own, apart from the sign-ins: the guesses of
		// strangers at the account do not stop its owner here.
		turn, err = s.logins.Reauth(ctx, found.Email)
		if err != nil {
			return nil, err
		}
		if !turn.Allowed {
			// As long as a comparison, like a refused sign-in.
			_, _, _ = s.passwords.Verify(plain, "")
			return nil, ErrWrongPassword.WithCause(errSlowed)
		}
	}

	ok, _, err := s.passwords.Verify(plain, found.Password)
	if err != nil {
		return nil, ErrPasswordHashFailed.WithCause(err)
	}
	if !ok {
		return nil, ErrWrongPassword
	}

	if s.logins != nil {
		// Like a sign-in: a request that ends here still clears the count.
		_ = s.logins.Succeeded(context.WithoutCancel(ctx), turn)
	}
	return found, nil
}

// ChangePassword replaces the password of a signed-in account that knows
// the current one, and signs it out everywhere but in the session of the
// request, current. A wrong current password is ErrWrongPassword; a new one
// the policy rejects is password.ErrTooShort, ErrTooLong or ErrBreached.
func (s *Service) ChangePassword(ctx context.Context, userID int64, current, currentPassword, newPassword string) error {
	if current == "" {
		// Without it the caller's own session would end with the others.
		return ErrCurrentSessionUnknown
	}
	found, err := s.reauthenticate(ctx, userID, currentPassword)
	if err != nil {
		return err
	}
	// Before the transaction: hashing takes long on purpose.
	hash, err := s.hash(ctx, newPassword)
	if err != nil {
		return err
	}

	return s.store.WithTx(ctx, func(ctx context.Context) error {
		replaced, err := s.users.ReplacePassword(ctx, userID, found.Password, hash)
		if err != nil {
			return err
		}
		if !replaced {
			// Replaced by someone else since it was checked above: what the
			// caller proved to know is no longer the password.
			return ErrWrongPassword
		}
		if err := s.sessions.RevokeOthers(ctx, userID, current); err != nil {
			if errors.Is(err, session.ErrNotFound) {
				// The session of the token ended since it was signed.
				return ErrCurrentSessionUnknown.WithCause(err)
			}
			return err
		}
		if err := s.users.SetPendingEmail(ctx, userID, ""); err != nil {
			return err
		}
		if s.logins != nil {
			// Whoever had the old password may hold a device token. This
			// client is a stranger at its next sign-in, once.
			if err := s.logins.Forget(ctx, found.Email); err != nil {
				return err
			}
		}
		s.forgetUser(ctx, userID)
		return s.store.Publish(ctx, EventPasswordChanged, PasswordChanged{UserID: userID, Email: found.Email, SignedIn: true})
	})
}

// emailChanges are the tokens of a change to email. The address is part of
// their purpose, so a token only confirms the address it was mailed to: the
// link sent to one address is worth nothing once the account waits on
// another.
func (s *Service) emailChanges(email string) *auth.OneTimeTokens {
	address := sha256.Sum256([]byte(user.NormalizeEmail(email)))
	return auth.NewOneTimeTokens(s.oneTime, purposeEmailChange+":"+hex.EncodeToString(address[:]), EmailChangeTTL)
}

// RequestEmailChange starts the change of a signed-in account's address to
// email, for a caller who knows the password: the address is kept as
// pending and a link is mailed to it. The account keeps its address until
// the link is followed (ConfirmEmailChange). Asking again replaces the
// pending address, and the link sent to the one before confirms nothing.
//
// A wrong password is ErrWrongPassword. An address another account uses,
// or the account's own, is user.ErrEmailTaken: the caller is signed in and
// knows the password, and registration answers the same about an address.
// A second request within emailChangeInterval is ErrEmailChangeTooSoon.
func (s *Service) RequestEmailChange(ctx context.Context, userID int64, currentPassword, email string) error {
	found, err := s.reauthenticate(ctx, userID, currentPassword)
	if err != nil {
		return err
	}

	switch _, err := s.users.GetByEmail(ctx, email); {
	case err == nil:
		return user.ErrEmailTaken
	case !errors.Is(err, user.ErrNotFound):
		return err
	}

	slot := s.now().Truncate(emailChangeInterval).Unix()
	key := fmt.Sprintf("%s:%d:%d", KindEmailChange.Name, found.ID, slot)

	return s.store.WithTx(ctx, func(ctx context.Context) error {
		// The password proven above may have been replaced since, by a
		// reset that also dropped the change that was waiting: this one
		// must not put it back. The write is the check.
		requested, err := s.users.RequestPendingEmail(ctx, found.ID, found.Password, email)
		if err != nil {
			return err
		}
		if !requested {
			return ErrWrongPassword
		}
		enqueued, err := s.store.EnqueueOnce(ctx, KindEmailChange, EmailChangeJob{UserID: found.ID}, key)
		if err != nil {
			return err
		}
		if !enqueued {
			// Returning it rolls the pending address back: the link that
			// was mailed a moment ago still confirms the address it names.
			return ErrEmailChangeTooSoon
		}
		s.forgetUser(ctx, found.ID)
		return nil
	})
}

// IssueEmailChange stores a new token for the change of address the
// account is waiting on and returns it with the account, whose PendingEmail
// is where the link goes. An account that is gone is user.ErrNotFound; one
// with no change waiting is ErrNoEmailChange.
//
// It is the job's half of RequestEmailChange.
func (s *Service) IssueEmailChange(ctx context.Context, userID int64) (*user.User, string, error) {
	found, err := s.users.Get(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	if found.PendingEmail == "" {
		return nil, "", ErrNoEmailChange
	}
	change, err := s.emailChanges(found.PendingEmail).Issue(ctx, strconv.FormatInt(found.ID, 10))
	if err != nil {
		return nil, "", err
	}
	return found, change, nil
}

// ConfirmEmailChange makes the pending address the signed-in account's,
// with the token of the link mailed to that address. The address is
// verified by that: its reader followed the link. A token that is unknown,
// expired, already used, of another account or of an address the account
// no longer waits on is auth.ErrInvalidOneTimeToken; an address another
// account took meanwhile is user.ErrEmailTaken.
func (s *Service) ConfirmEmailChange(ctx context.Context, userID int64, change string) error {
	return s.store.WithTx(ctx, func(ctx context.Context) error {
		before, err := s.users.Get(ctx, userID)
		if err != nil {
			return err
		}
		if before.PendingEmail == "" {
			// Never asked for, already confirmed, or dropped by a change of
			// password.
			return auth.ErrInvalidOneTimeToken
		}

		subject, err := s.emailChanges(before.PendingEmail).Redeem(ctx, change)
		if err != nil {
			return err
		}
		if subject != strconv.FormatInt(userID, 10) {
			// The link of another account that waits on the same address.
			// Returning the error rolls the redeem back: the token is still
			// that account's to use.
			return auth.ErrInvalidOneTimeToken
		}

		// A reset link mailed to the old address would give the account
		// back to whoever reads that mailbox. Before the account is
		// written: a reset takes its token first and the account second,
		// and in the same order here neither waits for the other in a
		// circle. A reset being mailed right now stores its token after
		// this commits, and then sees the new address (IssuePasswordReset).
		if err := s.resets.Void(ctx, subject); err != nil {
			return err
		}

		applied, err := s.users.ApplyPendingEmail(ctx, userID, before.PendingEmail)
		if err != nil {
			return err
		}
		if !applied {
			// The account asked for another address since it was read above.
			return auth.ErrInvalidOneTimeToken
		}
		if s.logins != nil {
			// The clients the account knew are kept under its address.
			// They follow it, and none stays under the old one, which
			// someone else may register.
			if err := s.logins.Moved(ctx, before.Email, before.PendingEmail); err != nil {
				return err
			}
		}
		s.forgetUser(ctx, userID)
		return s.store.Publish(ctx, EventEmailChanged, EmailChanged{UserID: userID, OldEmail: before.Email, NewEmail: before.PendingEmail})
	})
}

// ActiveSession is one of the user's sessions, as the user sees it.
type ActiveSession struct {
	ID         string    `json:"id" doc:"Identifies the session, to end it"`
	StartedAt  time.Time `json:"started_at" doc:"When the user signed in"`
	LastUsedAt time.Time `json:"last_used_at" doc:"When the session last got new tokens"`
	UserAgent  string    `json:"user_agent" doc:"What the client that last used the session called itself. Empty when it did not say"`
	Current    bool      `json:"current" doc:"Whether it is the session this request comes from"`
}

// Sessions lists the sessions of the user that can still get new tokens,
// the most recently used first. current is the session of the request,
// which is marked; empty marks none.
func (s *Service) Sessions(ctx context.Context, userID int64, current string) ([]ActiveSession, error) {
	sessions, err := s.sessions.List(ctx, userID)
	if err != nil {
		return nil, err
	}

	active := make([]ActiveSession, len(sessions))
	for i, one := range sessions {
		active[i] = ActiveSession{
			ID:         one.ID,
			StartedAt:  one.StartedAt,
			LastUsedAt: one.LastUsedAt,
			UserAgent:  one.UserAgent,
			Current:    one.ID == current,
		}
	}
	return active, nil
}

// EndSession signs one session of the user out: it gets no new tokens. One
// the user does not have is session.ErrNotFound. Its access token works
// until it expires.
func (s *Service) EndSession(ctx context.Context, userID int64, id string) error {
	return s.sessions.Revoke(ctx, userID, id)
}

// EndOtherSessions signs the user out everywhere but in the session of the
// request. A request whose token names no session is
// ErrCurrentSessionUnknown: without it there would be nothing to keep.
func (s *Service) EndOtherSessions(ctx context.Context, userID int64, current string) error {
	if current == "" {
		return ErrCurrentSessionUnknown
	}
	err := s.sessions.RevokeOthers(ctx, userID, current)
	if errors.Is(err, session.ErrNotFound) {
		// The session of the token ended since it was signed. Ending "the
		// others" would end every one.
		return ErrCurrentSessionUnknown.WithCause(err)
	}
	return err
}

// RequestEmailVerification has the verification link mailed again to the
// account's address. An account gets one every five minutes; asking again
// sooner does nothing, and neither does asking for a verified account.
func (s *Service) RequestEmailVerification(ctx context.Context, userID int64) error {
	slot := s.now().Truncate(emailVerificationInterval).Unix()
	key := fmt.Sprintf("%s:%d:%d", KindEmailVerification.Name, userID, slot)
	return s.store.Enqueue(ctx, KindEmailVerification, EmailVerificationJob{UserID: userID}, queue.Unique(key))
}

// IssueEmailVerification returns the account and the token of a new link
// that verifies its address, and voids the link it was sent before. A
// deleted account is user.ErrNotFound; one whose address is verified is
// ErrEmailAlreadyVerified.
func (s *Service) IssueEmailVerification(ctx context.Context, userID int64) (*user.User, string, error) {
	found, err := s.users.Get(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	if found.EmailVerified() {
		return nil, "", ErrEmailAlreadyVerified
	}
	verification, err := s.verifies.Issue(ctx, strconv.FormatInt(found.ID, 10))
	if err != nil {
		return nil, "", err
	}
	return found, verification, nil
}

// VerifyEmail records that the address of the signed-in account is its
// owner's, with the token of the link mailed to it. A token that is unknown,
// expired, used, replaced by a newer link or of another account is
// auth.ErrInvalidOneTimeToken.
//
// The link proves the mailbox and the session proves the password: it
// takes both. Someone can register an address that is not theirs; if the
// link alone verified it, the owner of the mailbox who followed it would
// verify an account whose password the registrant chose, and a sign-in at
// an identity provider would then link the owner to it. The owner who has
// no session takes the account with a password reset instead, which
// verifies the address too.
func (s *Service) VerifyEmail(ctx context.Context, userID int64, verification string) error {
	return s.store.WithTx(ctx, func(ctx context.Context) error {
		subject, err := s.verifies.Redeem(ctx, verification)
		if err != nil {
			return err
		}
		if subject != strconv.FormatInt(userID, 10) {
			// The link of another account. Returning the error rolls the
			// redeem back: the token is still that account's to use.
			return auth.ErrInvalidOneTimeToken
		}

		if err := s.users.MarkEmailVerified(ctx, userID); err != nil {
			return err
		}
		s.forgetUser(ctx, userID)
		return nil
	})
}

// RequireVerifiedEmail is the rule of the routes that are only for accounts
// with a verified address: nil for one, ErrEmailNotVerified otherwise. It
// reads what Me reads, so with a cache it costs no query.
func (s *Service) RequireVerifiedEmail(ctx context.Context, userID int64) error {
	me, err := s.Me(ctx, userID)
	if err != nil {
		return err
	}
	if !me.EmailVerified() {
		return ErrEmailNotVerified
	}
	return nil
}

// hash applies the password policy to plain and hashes it. The policy's
// errors go to the client as they are.
func (s *Service) hash(ctx context.Context, plain string) (string, error) {
	hash, err := s.passwords.Hash(ctx, plain)
	if err != nil {
		if _, declared := errors.AsType[*apperr.Error](err); declared {
			return "", err
		}
		return "", ErrPasswordHashFailed.WithCause(err)
	}
	return hash, nil
}

// purge deletes rows that are already ignored, from one table, to give
// their space back.
type purge struct {
	// name is the name of its step in the job: stable, since a job in the
	// queue remembers the ones it finished.
	name string
	run  func(ctx context.Context) error
}

// purges are what the daily job deletes: the refresh tokens and the
// one-time tokens whose time has passed, the counts of failed sign-ins
// nobody added to for a day, and the device tokens that ran out.
func (s *Service) purges() []purge {
	purges := []purge{
		{name: "refresh_tokens", run: func(ctx context.Context) error {
			_, err := s.sessions.DeleteExpired(ctx)
			return err
		}},
		{name: "one_time_tokens", run: func(ctx context.Context) error {
			_, err := s.oneTime.DeleteExpired(ctx)
			return err
		}},
	}
	if s.logins != nil {
		purges = append(purges, purge{name: "login_attempts", run: func(ctx context.Context) error {
			_, err := s.logins.DeleteStale(ctx)
			return err
		}})
	}
	return purges
}

// Me returns the signed-in account, without its password's hash. A deleted
// account is user.ErrNotFound.
func (s *Service) Me(ctx context.Context, userID int64) (*user.User, error) {
	load := func(ctx context.Context) (user.User, error) {
		found, err := s.users.Get(ctx, userID)
		if err != nil {
			return user.User{}, err
		}
		// Not serialized, so a cached answer never has it: nor does this one.
		found.Password = ""
		return *found, nil
	}

	var (
		me  user.User
		err error
	)
	if s.userCache == nil {
		me, err = load(ctx)
	} else {
		me, err = s.userCache.Remember(ctx, userCacheKey(userID), load)
	}
	if err != nil {
		return nil, err
	}
	return &me, nil
}

func userCacheKey(userID int64) string { return strconv.FormatInt(userID, 10) }

// forgetUser drops the cached copy of a user whose row was just written,
// once that write is committed. Dropped any earlier, any request in between
// would cache the old row again. A request that read the old row just before
// the commit can still store it after this: the cache's lifetime bounds that.
func (s *Service) forgetUser(ctx context.Context, userID int64) {
	if s.userCache == nil {
		return
	}
	postgres.AfterCommit(ctx, func(ctx context.Context) error {
		return s.userCache.Delete(ctx, userCacheKey(userID))
	})
}

func (s *Service) sessionFor(ctx context.Context, u *user.User) (*Session, error) {
	grant, err := s.refresher.Start(ctx, strconv.FormatInt(u.ID, 10))
	if err != nil {
		return nil, ErrTokenIssueFailed.WithCause(err)
	}

	// The access token names its session, so a request says which of the
	// user's sessions it comes from.
	access, err := s.tokens.Sign(u.ID, time.Now().Add(s.accessTTL), auth.WithSession(grant.Session))
	if err != nil {
		return nil, ErrTokenIssueFailed.WithCause(err)
	}

	return &Session{
		User:   *u,
		Tokens: Tokens{AccessToken: access, RefreshToken: grant.RefreshToken},
	}, nil
}
