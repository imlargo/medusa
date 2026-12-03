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
	"github.com/imlargo/medusa/postgres/queue/queuetest"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/mails"
	"github.com/imlargo/medusa/app/internal/session"
	"github.com/imlargo/medusa/app/internal/store"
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
	service := account.NewService(store.New(pool), user.NewRepository(pool), session.NewRepository(pool), auth.MustNewJWT[int64](strings.Repeat("s", 32)), time.Minute, time.Hour, 0)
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
