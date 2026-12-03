package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/admin"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/httpserver"
	"github.com/imlargo/medusa/lifecycle"
	"github.com/imlargo/medusa/metrics"
	"github.com/imlargo/medusa/postgres/events"
	"github.com/imlargo/medusa/postgres/onetime"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/postgres/queue/queueadmin"
	"github.com/imlargo/medusa/tracing"

	"github.com/imlargo/medusa/app/internal/account"
	"github.com/imlargo/medusa/app/internal/config"
	"github.com/imlargo/medusa/app/internal/mails"
	"github.com/imlargo/medusa/app/internal/org"
	"github.com/imlargo/medusa/app/internal/store"
	"github.com/imlargo/medusa/app/internal/user"
)

// kindPurgeIdempotencyKeys runs daily and deletes expired Idempotency-Key
// rows. It belongs to no feature: the table is the middleware's.
var kindPurgeIdempotencyKeys = queue.Kind[struct{}]{Name: "idempotency.purge", Timeout: 5 * time.Minute}

// kindPurgeOneTime deletes the tickets and sign-ins nobody took before they
// expired, when they are kept in Postgres (TICKET_STORE). It runs every few
// minutes and not nightly: starting a sign-in at a provider needs no
// account, and each start that is abandoned is a row until this runs.
var kindPurgeOneTime = queue.Kind[struct{}]{Name: "onetime.purge", Timeout: 5 * time.Minute}

// oneTimePurgeInterval is how often kindPurgeOneTime runs.
const oneTimePurgeInterval = 15 * time.Minute

// workerConcurrency is how many jobs of the default queue one worker process
// runs at once.
const workerConcurrency = 10

// publicConcurrency is how many jobs of account.QueuePublic it runs at a
// time. They are short: a lookup and a mail.
const publicConcurrency = 2

// NewWorker builds the process that runs queued jobs (cmd/worker): the same
// dependencies as the API, with the queue's worker where the HTTP API is.
// Any number of them can run; a job is claimed by one.
//
// It also listens on WORKER_PORT for /metrics, /health and the profiler, and for the queue
// admin at /queue/ when QUEUE_ADMIN_TOKEN is set: all the HTTP a worker
// serves, on a port that stays off the public network.
func NewWorker(ctx context.Context, name string) (*App, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}

	container, err := NewContainer(ctx, cfg, MinimalOptions())
	if err != nil {
		return nil, fmt.Errorf("initialize %s: %w", name, err)
	}
	if err := container.StartTracing(ctx, name); err != nil {
		return nil, errors.Join(fmt.Errorf("initialize %s: %w", name, err), container.Close())
	}

	jobs := store.NewJobs(container.DB)

	registry := prometheus.NewRegistry()
	jobMetrics, err := metrics.NewJobs(registry, queueStats(jobs))
	if err != nil {
		return nil, fmt.Errorf("initialize %s: %w", name, err)
	}

	worker := jobs.Worker(container.Logger,
		queue.Queues{queue.DefaultQueue: workerConcurrency, account.QueuePublic: publicConcurrency},
		queue.WithStopTimeout(cfg.Runtime.ShutdownTimeout),
		// A job runs as the request that enqueued it: its logs carry that
		// request's ID, and its handler sees that caller.
		queue.WithJobContext(func(ctx context.Context, job *queue.Job) context.Context {
			correlationID := job.CorrelationID
			if correlationID == "" {
				// A scheduled job has no request behind it: it starts an ID
				// of its own, which its logs, the jobs it enqueues and the
				// calls it makes then share.
				correlationID = uuid.New().String()
			}
			ctx = medusa.WithRequestID(ctx, correlationID)
			if caller, ok := auth.PrincipalFromMetadata(job.Metadata); ok {
				ctx = auth.WithPrincipal(ctx, caller)
			}
			// The job's span continues the trace of whatever enqueued it.
			return tracing.StartJob(ctx, job.Kind, job.Queue, job.Metadata)
		}),
		queue.WithOnFinish(func(ctx context.Context, job *queue.Job, took time.Duration, err error) {
			jobMetrics.ObserveRun(job.Queue, job.Kind, job.Waited, took, err)
			tracing.EndJob(ctx, err)
		}),
	)
	registerJobs(worker, jobs, container)

	listener := httpserver.New(workerAdmin(registry, jobs, container.Logger, cfg.Server.QueueAdminToken), container.Logger,
		httpserver.WithHost(cfg.Server.Host),
		httpserver.WithPort(cfg.Server.WorkerPort),
		httpserver.WithShutdownTimeout(adminShutdownTimeout),
	)

	return &App{
		App: lifecycle.New(
			lifecycle.WithName(name),
			lifecycle.WithServer(worker, listener),
			lifecycle.WithLogger(container.Logger),
		),
		Container: container,
	}, nil
}

// passwordResetPath is the page of the frontend that takes the token of a
// reset link, from the fragment of its URL, and asks for the new password.
const passwordResetPath = "/reset-password"

// verifyEmailPath is the page of the frontend that takes the token of a
// verification link, from the fragment of its URL, and sends it to
// POST /v1/auth/email/verify with the access token of the account, after a
// sign-in if the link is opened where there is none.
const verifyEmailPath = "/verify-email"

// invitationPath is the page of the frontend that takes the token of an
// invitation to an organization, and accepts or declines with it.
const invitationPath = "/invitation"

// changeEmailPath is the page of the frontend that takes the token of a
// change of address, from the fragment of its URL, and sends it to
// POST /v1/auth/email/change/confirm with the access token of the account,
// after a sign-in if the link is opened where there is none.
const changeEmailPath = "/change-email"

// registerJobs installs every subscriber and the handler of every kind of
// job, the way registerRoutes installs every route.
func registerJobs(worker *queue.Worker, jobs *queue.Client, c *Container) {
	subscribers := events.NewSubscribers(jobs)
	// Every subscriber below sends a message: they share the mail server
	// with the kinds of account/jobs.go, and its limit.
	mail := events.WithEnqueue(queue.ConcurrencyKey(mails.Concurrency.Key, mails.Concurrency.Limit))
	events.Subscribe(subscribers, account.EventRegistered, account.SubscriberWelcome, account.Welcome(user.NewRepository(c.DB), c.Mail, c.MailTemplates), mail)
	events.Subscribe(subscribers, account.EventRegistered, account.SubscriberVerifyEmail, account.VerifyNewAccount(c.Services.Account, c.Mail, c.MailTemplates, c.Config.Mail.FrontendURL+verifyEmailPath), mail)
	events.Subscribe(subscribers, account.EventPasswordChanged, account.SubscriberPasswordNotice, account.PasswordNotice(user.NewRepository(c.DB), c.Mail, c.MailTemplates), mail)
	events.Subscribe(subscribers, account.EventEmailChanged, account.SubscriberEmailNotice, account.EmailNotice(user.NewRepository(c.DB), c.Mail, c.MailTemplates), mail)
	events.Subscribe(subscribers, account.EventProviderLinked, account.SubscriberProviderNotice, account.ProviderNotice(c.Mail, c.MailTemplates), mail)
	subscribers.Attach(worker)

	account.KindEmailVerification.Register(worker, account.SendEmailVerification(c.Services.Account, c.Mail, c.MailTemplates, c.Config.Mail.FrontendURL+verifyEmailPath))
	account.KindEmailChange.Register(worker, account.SendEmailChange(c.Services.Account, c.Mail, c.MailTemplates, c.Config.Mail.FrontendURL+changeEmailPath))
	account.KindPasswordReset.Register(worker, account.SendPasswordReset(c.Services.Account, c.Mail, c.MailTemplates, c.Config.Mail.FrontendURL+passwordResetPath))

	org.KindInvitation.Register(worker, org.SendInvitation(c.Services.Org, c.Mail, c.MailTemplates, c.Config.Mail.FrontendURL+invitationPath))
	org.KindPurgeInvitations.Register(worker, org.PurgeInvitations(c.Services.Org))

	// Daily, at a quiet hour. With CatchUp a deploy at that minute delays the
	// run instead of skipping it. Not coalesced: the job runs in steps, and
	// a run that skips the steps an earlier attempt finished must not stand
	// in for the job of another day.
	account.KindPurgeSessions.Register(worker, account.PurgeSessions(c.Services.Account))
	// At night where the deployment's users are (SCHEDULE_TIME_ZONE).
	night := queue.TimeZone(c.Config.Runtime.ScheduleZone)
	account.KindPurgeSessions.Schedule(worker, "17 3 * * *", struct{}{}, queue.CatchUp(6*time.Hour), night)
	org.KindPurgeInvitations.Schedule(worker, "27 3 * * *", struct{}{}, queue.CatchUp(6*time.Hour), night)

	// Expired Idempotency-Key rows are already free keys; this gives their
	// space back.
	kindPurgeIdempotencyKeys.Register(worker, func(ctx context.Context, _ struct{}) error {
		_, err := c.Idempotency.Purge(ctx)
		return err
	}, queue.Coalesce())
	kindPurgeIdempotencyKeys.Schedule(worker, "47 3 * * *", struct{}{}, queue.CatchUp(6*time.Hour), night)

	// A ticket nobody used is a row until this deletes it. Enqueued only
	// where the tickets are rows; the handler is registered either way, for
	// the jobs a deployment left behind when it changed its setting.
	kindPurgeOneTime.Register(worker, func(ctx context.Context, _ struct{}) error {
		_, err := onetime.Purge(ctx, c.DB)
		return err
	}, queue.Coalesce())
	if c.Config.Runtime.TicketStore == config.TicketStorePostgres {
		kindPurgeOneTime.Periodic(worker, oneTimePurgeInterval, struct{}{})
	}
}

// queueStats adapts the queue's state to what the metrics package exports.
func queueStats(jobs *queue.Client) func(ctx context.Context) ([]metrics.QueueStats, error) {
	return func(ctx context.Context) ([]metrics.QueueStats, error) {
		stats, err := jobs.Stats(ctx)
		if err != nil {
			return nil, err
		}

		out := make([]metrics.QueueStats, len(stats))
		for i, s := range stats {
			out[i] = metrics.QueueStats{
				Queue: s.Queue, Ready: s.Ready, Scheduled: s.Scheduled,
				Running: s.Running, Failed: s.Failed, OldestReady: s.OldestReady,
			}
		}
		return out, nil
	}
}

// queueAdminPath is where the worker serves the queue admin.
const queueAdminPath = "/queue"

// workerAdmin serves what an orchestrator and a metrics scraper ask a
// worker, and with a token, what an operator asks of the queue.
func workerAdmin(registry *prometheus.Registry, jobs *queue.Client, logger *slog.Logger, queueAdminToken string) http.Handler {
	mux := admin.New(logger, admin.WithMetrics(promhttp.HandlerFor(registry, promhttp.HandlerOpts{})), admin.WithPprof())
	if queueAdminToken != "" {
		// Without payloads: some of this app's jobs carry an email address.
		// Their errors are shown as the log has them: a mail server's
		// rejection can quote the address it refused.
		operator := queueadmin.New(jobs, logger, queueAdminToken, queueadmin.WithoutPayloads())
		mux.Handle(queueAdminPath+"/", http.StripPrefix(queueAdminPath, operator))
	}
	return mux
}
