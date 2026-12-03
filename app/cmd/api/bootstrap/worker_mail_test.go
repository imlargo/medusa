package bootstrap

import (
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/mail/mailtest"
	"github.com/imlargo/medusa/postgres/events/eventstest"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/identity"
	"github.com/imlargo/medusa/app/internal/mails"
	"github.com/imlargo/medusa/app/internal/org"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/token"
	"github.com/imlargo/medusa/app/internal/user"
)

// Every job that sends a message waits for a place at the mail server,
// whether a request enqueued it or an event did: a job without the key
// would send next to the four the server was promised.
func TestEveryMailJobSharesTheMailServersLimit(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, migrations.FS)
	if err := queue.Install(t.Context(), pool); err != nil {
		t.Fatalf("install the job queue: %v", err)
	}
	templates, err := mails.Load()
	if err != nil {
		t.Fatalf("load the mail templates: %v", err)
	}
	shared := store.New(pool)
	service := account.NewService(shared, user.NewRepository(pool), session.NewRepository(pool), token.NewRepository(pool), identity.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
	container := newTestContainer(t, func(c *Container) {
		c.DB = pool
		c.Mail = &mailtest.Sender{}
		c.MailTemplates = templates
		c.Services = &Services{Account: service}
	})
	jobs := store.NewJobs(pool)
	worker := jobs.Worker(container.Logger, queue.Queues{queue.DefaultQueue: 1})
	registerJobs(worker, jobs, container)

	// An event with two subscribers that send mail, and one job of each
	// kind that does.
	registered, err := service.Register(t.Context(), "ada@example.com", "correct horse")
	if err != nil {
		t.Fatalf("Register() = %v", err)
	}
	eventstest.Dispatch(t, worker)
	if err := shared.Enqueue(t.Context(), account.KindPasswordReset, account.PasswordResetJob{Email: "ada@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := shared.Enqueue(t.Context(), account.KindEmailVerification, account.EmailVerificationJob{UserID: registered.User.ID}); err != nil {
		t.Fatal(err)
	}
	if err := shared.Enqueue(t.Context(), account.KindEmailChange, account.EmailChangeJob{UserID: registered.User.ID}); err != nil {
		t.Fatal(err)
	}

	if err := shared.Enqueue(t.Context(), org.KindInvitation, org.InvitationJob{InvitationID: 1}); err != nil {
		t.Fatal(err)
	}

	var limited, unlimited int
	err = pool.QueryRow(t.Context(), `
		SELECT count(*) FILTER (WHERE concurrency_key = $1 AND concurrency_limit = $2),
		       count(*) FILTER (WHERE concurrency_key IS DISTINCT FROM $1)
		FROM medusa_jobs WHERE status = 'queued'`,
		mails.Concurrency.Key, mails.Concurrency.Limit).Scan(&limited, &unlimited)
	if err != nil {
		t.Fatal(err)
	}
	if limited != 6 || unlimited != 0 {
		t.Errorf("%d waiting jobs share the mail limit and %d do not, want all 6: two subscribers and four kinds", limited, unlimited)
	}
}
