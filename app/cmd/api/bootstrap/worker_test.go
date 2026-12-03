package bootstrap

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/auth/password"
	"github.com/imlargo/medusa/mail/mailtest"
	"github.com/imlargo/medusa/postgres/events/eventstest"
	"github.com/imlargo/medusa/postgres/onetime"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/postgres/queue/queuetest"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/config"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/identity"
	"github.com/imlargo/medusa/app/internal/mails"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/token"
	"github.com/imlargo/medusa/app/internal/user"
)

// A registration is followed through the worker's own wiring, one step at a
// time: the event it publishes, the job that event becomes for the welcome
// subscriber, and the mail that job sends. Nothing runs in the background,
// so there is nothing to wait for.
func TestARegistrationIsWelcomedByMail(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}

	outbox := &mailtest.Sender{}
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}
	service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
	container := newTestContainer(t, func(c *Container) {
		c.DB = pool
		c.Mail = outbox
		c.MailTemplates = templates
		c.Services = &Services{Account: service}
	})

	jobs := store.NewJobs(pool)
	worker := jobs.Worker(container.Logger, queue.Queues{queue.DefaultQueue: 1})
	registerJobs(worker, jobs, container)

	registered, err := service.Register(t.Context(), "Ada@Example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}

	published := eventstest.Published[account.Registered](t, pool, account.EventRegistered)
	if len(published) != 1 || published[0].Data.UserID != registered.User.ID {
		t.Fatalf("published %+v, want one %s event for user %d", published, account.EventRegistered, registered.User.ID)
	}
	if sent := outbox.Sent(); len(sent) != 0 {
		t.Fatalf("sent %+v inside the request, want mail to wait for the worker", sent)
	}

	eventstest.Dispatch(t, worker)
	if err := queuetest.RunNext(t, worker, account.SubscriberWelcome); err != nil {
		t.Fatalf("the welcome subscriber = %v", err)
	}

	if welcomes := outbox.Sent().To("ada@example.com").Subject("Welcome"); len(welcomes) != 1 {
		t.Errorf("sent %+v, want one welcome to ada@example.com", outbox.Sent())
	}
}

// A forgotten password, through the worker's own wiring: the request
// becomes a job, the job mails a link, the link sets the password and ends
// every session, and the owner of the account is told.
func TestAForgottenPasswordIsResetByMail(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}

	outbox := &mailtest.Sender{}
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}
	service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
	container := newTestContainer(t, func(c *Container) {
		c.DB = pool
		c.Mail = outbox
		c.MailTemplates = templates
		c.Services = &Services{Account: service}
		c.Config.Mail.FrontendURL = "https://app.example.com"
	})

	jobs := store.NewJobs(pool)
	worker := jobs.Worker(container.Logger, queue.Queues{queue.DefaultQueue: 1})
	registerJobs(worker, jobs, container)
	ctx := t.Context()

	registered, err := service.Register(ctx, "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	// The registration's own event, out of the way.
	eventstest.Dispatch(t, worker)
	if err := queuetest.RunNext(t, worker, account.SubscriberWelcome); err != nil {
		t.Fatalf("the welcome subscriber = %v", err)
	}

	// Asked three times in a row, in any letter case: the address is mailed
	// once per interval. Three calls in a row span two of them at most.
	for range 3 {
		if err := service.RequestPasswordReset(ctx, " ADA@example.com"); err != nil {
			t.Fatalf("RequestPasswordReset() = %v", err)
		}
	}
	asked := queuetest.Enqueued[account.PasswordResetJob](t, pool, account.KindPasswordReset.Name)
	if len(asked) == 0 || len(asked) > 2 || asked[0].Email != "ada@example.com" {
		t.Fatalf("enqueued %+v, want one job per interval for ada@example.com", asked)
	}
	if sent := outbox.Sent().Subject("Reset your password"); len(sent) != 0 {
		t.Fatalf("sent %+v inside the request, want the mail to wait for the worker", sent)
	}

	if err := queuetest.RunNext(t, worker, account.KindPasswordReset.Name); err != nil {
		t.Fatalf("the reset job = %v", err)
	}
	resets := outbox.Sent().To("ada@example.com").Subject("Reset your password")
	if len(resets) != 1 {
		t.Fatalf("sent %+v, want one reset link to ada@example.com", outbox.Sent())
	}
	const link = "https://app.example.com/reset-password#token="
	_, after, found := strings.Cut(resets[0].Text, link)
	resetToken, _, _ := strings.Cut(after, "\n")
	if !found || resetToken == "" || !strings.Contains(resets[0].HTML, link+resetToken) {
		t.Fatalf("the reset mail = %+v, want the link to the frontend in the text and the HTML", resets[0])
	}

	// A password the policy refuses leaves the link usable.
	if err := service.ResetPassword(ctx, resetToken, "short"); !errors.Is(err, password.ErrTooShort) {
		t.Fatalf("ResetPassword() with a short password = %v, want password.ErrTooShort", err)
	}
	if err := service.ResetPassword(ctx, resetToken, "a brand new passphrase"); err != nil {
		t.Fatalf("ResetPassword() = %v", err)
	}

	if _, err := service.Login(ctx, "ada@example.com", "correct horse", ""); !errors.Is(err, account.ErrInvalidCredentials) {
		t.Errorf("Login() with the old password = %v, want ErrInvalidCredentials", err)
	}
	if _, err := service.Login(ctx, "ada@example.com", "a brand new passphrase", ""); err != nil {
		t.Errorf("Login() with the new password = %v", err)
	}
	// The session from before the reset is over.
	if _, err := service.Refresh(ctx, registered.Tokens.RefreshToken); !errors.Is(err, auth.ErrInvalidRefreshToken) {
		t.Errorf("Refresh() of a session from before the reset = %v, want auth.ErrInvalidRefreshToken", err)
	}
	// The link worked once.
	if err := service.ResetPassword(ctx, resetToken, "yet another passphrase"); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("ResetPassword() with a used link = %v, want auth.ErrInvalidOneTimeToken", err)
	}

	// One reset, one notice: the refused attempts published nothing.
	if changed := eventstest.Published[account.PasswordChanged](t, pool, account.EventPasswordChanged); len(changed) != 1 || changed[0].Data.UserID != registered.User.ID {
		t.Fatalf("published %+v, want one %s event for user %d", changed, account.EventPasswordChanged, registered.User.ID)
	}
	eventstest.Dispatch(t, worker)
	if err := queuetest.RunNext(t, worker, account.SubscriberPasswordNotice); err != nil {
		t.Fatalf("the password notice subscriber = %v", err)
	}
	if notices := outbox.Sent().To("ada@example.com").Subject("Your password was changed"); len(notices) != 1 {
		t.Errorf("sent %+v, want one notice to ada@example.com", outbox.Sent())
	}
}

// The job of an address nobody has ends without a mail and without an
// error: there is nothing to retry and nobody to tell.
func TestAResetForNobodyMailsNothing(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}

	outbox := &mailtest.Sender{}
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}
	service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
	container := newTestContainer(t, func(c *Container) {
		c.DB = pool
		c.Mail = outbox
		c.MailTemplates = templates
		c.Services = &Services{Account: service}
		c.Config.Mail.FrontendURL = "https://app.example.com"
	})

	jobs := store.NewJobs(pool)
	worker := jobs.Worker(container.Logger, queue.Queues{queue.DefaultQueue: 1})
	registerJobs(worker, jobs, container)

	if err := service.RequestPasswordReset(t.Context(), "nobody@example.com"); err != nil {
		t.Fatalf("RequestPasswordReset() = %v", err)
	}
	if err := queuetest.RunNext(t, worker, account.KindPasswordReset.Name); err != nil {
		t.Fatalf("the reset job of an address nobody has = %v, want nil", err)
	}
	if sent := outbox.Sent(); len(sent) != 0 {
		t.Errorf("sent %+v, want nothing", sent)
	}
}

// A new account is mailed a link, through the worker's own wiring. Until
// the link is followed the account's address is not verified; it works
// once, and nothing more is mailed to an address that is verified.
func TestANewAccountVerifiesItsAddressByMail(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}

	outbox := &mailtest.Sender{}
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}
	service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
	container := newTestContainer(t, func(c *Container) {
		c.DB = pool
		c.Mail = outbox
		c.MailTemplates = templates
		c.Services = &Services{Account: service}
		c.Config.Mail.FrontendURL = "https://app.example.com"
	})

	jobs := store.NewJobs(pool)
	worker := jobs.Worker(container.Logger, queue.Queues{queue.DefaultQueue: 1})
	registerJobs(worker, jobs, container)
	ctx := t.Context()

	registered, err := service.Register(ctx, "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	userID := registered.User.ID
	if registered.User.EmailVerified() {
		t.Fatal("a new account has a verified address, want it unverified")
	}

	eventstest.Dispatch(t, worker)
	if err := queuetest.RunNext(t, worker, account.SubscriberVerifyEmail); err != nil {
		t.Fatalf("the verification subscriber = %v", err)
	}
	verifications := outbox.Sent().To("ada@example.com").Subject("Verify your email address")
	if len(verifications) != 1 {
		t.Fatalf("sent %+v, want one verification link to ada@example.com", outbox.Sent())
	}
	const link = "https://app.example.com/verify-email#token="
	_, after, found := strings.Cut(verifications[0].Text, link)
	verification, _, _ := strings.Cut(after, "\n")
	if !found || verification == "" || !strings.Contains(verifications[0].HTML, link+verification) {
		t.Fatalf("the verification mail = %+v, want the link to the frontend in the text and the HTML", verifications[0])
	}

	if err := service.RequireVerifiedEmail(ctx, userID); !errors.Is(err, account.ErrEmailNotVerified) {
		t.Errorf("RequireVerifiedEmail() before the link is followed = %v, want ErrEmailNotVerified", err)
	}
	// A link for a reset verifies nothing: the purposes do not mix.
	_, reset, err := service.IssuePasswordReset(ctx, "ada@example.com")
	if err != nil {
		t.Fatalf("IssuePasswordReset() = %v", err)
	}
	if err := service.VerifyEmail(ctx, userID, reset); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("VerifyEmail() with a reset token = %v, want auth.ErrInvalidOneTimeToken", err)
	}

	if err := service.VerifyEmail(ctx, userID, verification); err != nil {
		t.Fatalf("VerifyEmail() = %v", err)
	}
	if err := service.RequireVerifiedEmail(ctx, userID); err != nil {
		t.Errorf("RequireVerifiedEmail() after the link is followed = %v, want nil", err)
	}
	if err := service.VerifyEmail(ctx, userID, verification); !errors.Is(err, auth.ErrInvalidOneTimeToken) {
		t.Errorf("VerifyEmail() with a used link = %v, want auth.ErrInvalidOneTimeToken", err)
	}

	// Asked to send it again: the job finds the address verified and mails
	// nothing.
	if err := service.RequestEmailVerification(ctx, userID); err != nil {
		t.Fatalf("RequestEmailVerification() = %v", err)
	}
	if err := queuetest.RunNext(t, worker, account.KindEmailVerification.Name); err != nil {
		t.Fatalf("the verification job of a verified account = %v, want nil", err)
	}
	if again := outbox.Sent().Subject("Verify your email address"); len(again) != 1 {
		t.Errorf("sent %+v, want no second verification link", outbox.Sent())
	}
}

// A change of address through the worker's real wiring: the link goes to
// the new address, the notice to the old one, and a change of password is
// told to the address the account has when it changes.
func TestAccountChangesAreMailed(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}

	outbox := &mailtest.Sender{}
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}
	tokens := auth.MustNewJWT[int64](strings.Repeat("s", 32))
	service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), tokens, time.Minute, time.Hour, 0)
	container := newTestContainer(t, func(c *Container) {
		c.DB = pool
		c.Mail = outbox
		c.MailTemplates = templates
		c.Services = &Services{Account: service}
		c.Config.Mail.FrontendURL = "https://app.example.com"
	})

	jobs := store.NewJobs(pool)
	worker := jobs.Worker(container.Logger, queue.Queues{queue.DefaultQueue: 1})
	registerJobs(worker, jobs, container)
	ctx := t.Context()

	registered, err := service.Register(ctx, "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	userID := registered.User.ID
	claims, err := tokens.Parse(registered.Tokens.AccessToken)
	if err != nil {
		t.Fatalf("Parse() = %v", err)
	}
	// The registration's event, which this test does not follow.
	eventstest.Dispatch(t, worker)

	if err := service.RequestEmailChange(ctx, userID, "correct horse", "ada@new.example.com"); err != nil {
		t.Fatalf("RequestEmailChange() = %v", err)
	}
	if err := queuetest.RunNext(t, worker, account.KindEmailChange.Name); err != nil {
		t.Fatalf("the email change job = %v", err)
	}
	links := outbox.Sent().To("ada@new.example.com").Subject("Confirm your new email address")
	if len(links) != 1 {
		t.Fatalf("sent %+v, want one link to the new address", outbox.Sent())
	}
	const link = "https://app.example.com/change-email#token="
	_, after, found := strings.Cut(links[0].Text, link)
	change, _, _ := strings.Cut(after, "\n")
	if !found || change == "" || !strings.Contains(links[0].HTML, link+change) {
		t.Fatalf("the mail = %+v, want the link to the frontend in the text and the HTML", links[0])
	}

	if err := service.ConfirmEmailChange(ctx, userID, change); err != nil {
		t.Fatalf("ConfirmEmailChange() = %v", err)
	}
	eventstest.Dispatch(t, worker)
	if err := queuetest.RunNext(t, worker, account.SubscriberEmailNotice); err != nil {
		t.Fatalf("the email notice subscriber = %v", err)
	}
	notices := outbox.Sent().To("ada@example.com").Subject("Your email address was changed")
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "ada@new.example.com") {
		t.Errorf("sent %+v, want one notice to the old address that names the new one", outbox.Sent())
	}

	if err := service.ChangePassword(ctx, userID, claims.Session, "correct horse", "a new passphrase"); err != nil {
		t.Fatalf("ChangePassword() = %v", err)
	}
	eventstest.Dispatch(t, worker)
	if err := queuetest.RunNext(t, worker, account.SubscriberPasswordNotice); err != nil {
		t.Fatalf("the password notice subscriber = %v", err)
	}
	told := outbox.Sent().To("ada@new.example.com").Subject("Your password was changed")
	if len(told) != 1 || !strings.Contains(told[0].Text, "Every other device was signed out") {
		t.Errorf("sent %+v, want one notice that says the other devices were signed out", outbox.Sent())
	}
}

// The daily purge through the worker's real wiring: each table it clears is
// a step the job remembers, so a run that is cut short does not start over.
func TestThePurgeRunsInStepsTheJobRemembers(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}

	tokens := auth.MustNewJWT[int64](strings.Repeat("s", 32))
	service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), tokens, time.Minute, time.Hour, 0)
	container := newTestContainer(t, func(c *Container) {
		c.DB = pool
		c.Services = &Services{Account: service}
	})

	jobs := store.NewJobs(pool)
	worker := jobs.Worker(container.Logger, queue.Queues{queue.DefaultQueue: 1})
	registerJobs(worker, jobs, container)

	id, _, err := account.KindPurgeSessions.Enqueue(t.Context(), jobs, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if err := queuetest.RunNext(t, worker, account.KindPurgeSessions.Name); err != nil {
		t.Fatalf("the purge = %v, want nil", err)
	}

	var steps string
	if err := pool.QueryRow(t.Context(), "SELECT steps::text FROM medusa_jobs WHERE id = $1", id).Scan(&steps); err != nil {
		t.Fatal(err)
	}
	if want := `{"refresh_tokens": {}, "one_time_tokens": {}}`; steps != want {
		t.Errorf("the steps of the purge = %s, want %s", steps, want)
	}
}

// The worker deletes the tickets nobody used in time, and leaves the ones
// that can still be redeemed.
func TestTheWorkerPurgesTheTicketsNobodyUsed(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	ctx := t.Context()
	if err := queue.Install(ctx, pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	if err := onetime.Install(ctx, pool); err != nil {
		t.Fatalf("Install() = %v", err)
	}
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}
	service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
	container := newTestContainer(t, func(c *Container) {
		c.DB = pool
		c.Config.Runtime.TicketStore = config.TicketStorePostgres
		c.Mail = &mailtest.Sender{}
		c.MailTemplates = templates
		c.Services = &Services{Account: service}
	})
	ada := auth.Principal{Kind: auth.KindUser, Subject: "42", Method: auth.MethodJWT}
	if _, err := container.streamTickets().Issue(ctx, ada); err != nil {
		t.Fatalf("Issue() = %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE medusa_one_time SET expires_at = now() - interval '1 second'"); err != nil {
		t.Fatalf("expire the ticket: %v", err)
	}
	kept, err := container.streamTickets().Issue(ctx, ada)
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}

	jobs := store.NewJobs(pool)
	worker := jobs.Worker(container.Logger, queue.Queues{queue.DefaultQueue: 1})
	registerJobs(worker, jobs, container)
	if _, _, err := kindPurgeOneTime.Enqueue(ctx, jobs, struct{}{}); err != nil {
		t.Fatalf("Enqueue() = %v", err)
	}
	if err := queuetest.RunNext(t, worker, kindPurgeOneTime.Name); err != nil {
		t.Fatalf("the purge = %v", err)
	}

	var left int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM medusa_one_time").Scan(&left); err != nil {
		t.Fatalf("count the tickets: %v", err)
	}
	if left != 1 {
		t.Errorf("%d tickets are left after the purge, want the one that has not expired", left)
	}
	if _, err := container.streamTickets().Redeem(ctx, kept.Value); err != nil {
		t.Errorf("Redeem() of a ticket in time, after the purge = %v", err)
	}
}
