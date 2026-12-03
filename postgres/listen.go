package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MaxNotifyPayload is the most bytes a notification carries: Postgres
// refuses a longer payload.
const MaxNotifyPayload = 7999

// maxChannel is the longest name a channel can have: an identifier of
// Postgres, which cuts a longer one silently.
const maxChannel = 63

const (
	// listenConnectTimeout bounds opening the connection and subscribing.
	listenConnectTimeout = 10 * time.Second
	// listenCheckEvery is how long the listener waits in silence before it
	// asks the server whether the connection is still there. A connection
	// cut without a word, by a firewall or a failover, looks like silence.
	listenCheckEvery = 30 * time.Second
	// listenCheckTimeout bounds that question.
	listenCheckTimeout = 5 * time.Second

	listenMinBackoff = 500 * time.Millisecond
	listenMaxBackoff = 30 * time.Second
)

// Notify sends payload to whoever listens to channel in this database
// (NOTIFY). On a transaction it is sent when the transaction commits, and
// never if it rolls back; identical notifications of one transaction arrive
// as one.
//
// A notification is a hint, not a queue: it reaches the listeners connected
// at that moment and nobody else. What must not be lost is written to a
// table, and the notification says to go and read it.
//
// A commit that notifies takes a lock, one for the whole server, and keeps
// it until the commit is on disk: the transactions that notify commit one
// at a time, in every database of the server, so their rate is bounded by
// how long a commit takes (hundreds a second on a disk that takes
// milliseconds, fewer with a synchronous replica).
func Notify(ctx context.Context, conn Conn, channel, payload string) error {
	if err := checkChannel(channel); err != nil {
		return err
	}
	if len(payload) > MaxNotifyPayload {
		return fmt.Errorf("postgres: notify %s: the payload has %d bytes, and a notification carries at most %d", channel, len(payload), MaxNotifyPayload)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_notify($1, $2)", channel, payload); err != nil {
		return fmt.Errorf("postgres: notify %s: %w", channel, err)
	}
	return nil
}

func checkChannel(channel string) error {
	if channel == "" || len(channel) > maxChannel {
		return fmt.Errorf("postgres: the channel %q must have between 1 and %d bytes", channel, maxChannel)
	}
	return nil
}

// Listener receives the notifications of the channels it handles
// (LISTEN), on a connection of its own that it opens again when it drops.
//
//	listener := postgres.NewListener(pool, logger)
//	listener.Handle("orders", func(ctx context.Context, payload string) { ... })
//	// lifecycle.WithServer(listener), or: go listener.Start(ctx)
//
// It promises little, like the notifications themselves. A notification
// sent while the connection was down, or before Start had subscribed, is
// never delivered, and nothing says one was missed. [WithOnListening] runs
// each time the listener is subscribed again: read there what may have been
// missed, and keep a poll for the rest.
//
// It does not work through PgBouncer in transaction mode, where a
// connection of the server is lent for one transaction: the subscription
// would stay on a connection that is no longer this one. Give it a direct
// connection with [WithListenerConnect]. Sending, with [Notify], works
// through it.
type Listener struct {
	connect     func(ctx context.Context) (*pgx.Conn, error)
	logger      *slog.Logger
	onListening func(ctx context.Context)

	mu       sync.Mutex
	handlers map[string]func(ctx context.Context, payload string)

	// dials is whether connect was given, and the pool is not needed.
	dials bool

	started atomic.Bool
	stop    context.CancelFunc
	stopped context.Context
	done    chan struct{}
}

// ListenerOption configures a Listener.
type ListenerOption func(*Listener)

// WithListenerConnect opens the listener's connection with connect, in
// place of a new connection with the configuration of the pool. It is for a
// pool that goes through PgBouncer in transaction mode: connect then dials
// the database itself.
func WithListenerConnect(connect func(ctx context.Context) (*pgx.Conn, error)) ListenerOption {
	return func(l *Listener) { l.connect, l.dials = connect, true }
}

// WithOnListening runs fn each time the listener has subscribed to its
// channels: once after Start, and again after every reconnection. What was
// notified in between is lost, so fn is where to look at the state the
// notifications are about. It runs in the listener's goroutine, before any
// notification of that connection is handled.
func WithOnListening(fn func(ctx context.Context)) ListenerOption {
	return func(l *Listener) { l.onListening = fn }
}

// NewListener creates a listener that connects to the database of pool,
// with a connection that is not one of the pool's. The pool may be nil with
// [WithListenerConnect]; without either it panics.
func NewListener(pool *pgxpool.Pool, logger *slog.Logger, opts ...ListenerOption) *Listener {
	if logger == nil {
		logger = slog.Default()
	}
	stopped, stop := context.WithCancel(context.Background())
	l := &Listener{
		connect: func(ctx context.Context) (*pgx.Conn, error) {
			return pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
		},
		logger:   logger,
		handlers: make(map[string]func(ctx context.Context, payload string)),
		stop:     stop,
		stopped:  stopped,
		done:     make(chan struct{}),
	}
	for _, opt := range opts {
		opt(l)
	}
	if pool == nil && !l.dials {
		panic("postgres: a listener needs a pool, or WithListenerConnect")
	}
	return l
}

// Handle calls fn with the payload of each notification of channel. Call
// it before Start: it panics after, on a second handler for a channel, and
// on a name Postgres would not take as it is.
//
// Every handler runs in the listener's one goroutine, in the order the
// notifications arrive: a handler that takes long holds the others back.
// Hand the work on, to a channel or a job. A panic in fn is logged and the
// listener goes on.
func (l *Listener) Handle(channel string, fn func(ctx context.Context, payload string)) {
	if err := checkChannel(channel); err != nil {
		panic(err.Error())
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.started.Load() {
		panic("postgres: Listener.Handle of " + channel + " after Start")
	}
	if _, taken := l.handlers[channel]; taken {
		panic("postgres: the channel " + channel + " already has a handler")
	}
	l.handlers[channel] = fn
}

// Start listens until Stop is called or ctx is canceled, and returns nil
// then. A connection that drops is opened again, after a wait that grows
// from half a second to thirty.
func (l *Listener) Start(ctx context.Context) error {
	l.mu.Lock()
	if !l.started.CompareAndSwap(false, true) {
		l.mu.Unlock()
		return errors.New("postgres: the listener was already started")
	}
	l.mu.Unlock()
	defer close(l.done)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(l.stopped, cancel)()

	wait := listenMinBackoff
	for ctx.Err() == nil && l.stopped.Err() == nil {
		connected := time.Now()
		subscribed, err := l.listen(ctx)
		if ctx.Err() != nil {
			break
		}
		// A connection that listens and drops at once is not a recovery:
		// the waits keep growing until one lasts.
		if subscribed && time.Since(connected) >= listenMaxBackoff {
			wait = listenMinBackoff
		}
		// A fifth either way, so the listeners of a deployment do not
		// all come back in the same instant.
		retryIn := wait - wait/5 + rand.N(2*wait/5+1) //nolint:gosec // G404: jitter spreads reconnections out, it guards nothing
		l.logger.WarnContext(ctx, "postgres listener is not connected", slog.Any("error", err), slog.Duration("retry_in", retryIn))

		timer := time.NewTimer(retryIn)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		wait = min(wait*2, listenMaxBackoff)
	}
	return nil
}

// Stop ends Start and waits for it to return, until ctx is done. Before
// Start, it makes Start return at once.
func (l *Listener) Stop(ctx context.Context) error {
	l.stop()
	if !l.started.Load() {
		return nil
	}
	select {
	case <-l.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("postgres: stop the listener: %w", ctx.Err())
	}
}

// listen holds one connection for as long as it lives. subscribed reports
// whether it got as far as listening.
func (l *Listener) listen(ctx context.Context) (subscribed bool, err error) {
	l.mu.Lock()
	channels := make([]string, 0, len(l.handlers))
	for channel := range l.handlers {
		channels = append(channels, channel)
	}
	l.mu.Unlock()
	slices.Sort(channels)

	connectCtx, cancel := context.WithTimeout(ctx, listenConnectTimeout)
	conn, err := l.connect(connectCtx)
	if err != nil {
		cancel()
		return false, fmt.Errorf("connect: %w", err)
	}
	defer func() {
		closeCtx, cancelClose := context.WithTimeout(context.WithoutCancel(ctx), listenCheckTimeout)
		defer cancelClose()
		_ = conn.Close(closeCtx)
	}()

	for _, channel := range channels {
		// Quoted, so that the name is the one Notify sends to, capitals
		// included.
		if _, err := conn.Exec(connectCtx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
			cancel()
			return false, fmt.Errorf("listen to %s: %w", channel, err)
		}
	}
	cancel()

	l.logger.InfoContext(ctx, "postgres listener is listening", slog.Any("channels", channels))
	if l.onListening != nil {
		l.guard(ctx, "WithOnListening", func() { l.onListening(ctx) })
	}

	for {
		waitCtx, cancelWait := context.WithTimeout(ctx, listenCheckEvery)
		notification, err := conn.WaitForNotification(waitCtx)
		cancelWait()

		switch {
		case err == nil && notification == nil:
			// The configuration has an OnNotification of its own, which
			// took it.
		case err == nil:
			l.mu.Lock()
			handle := l.handlers[notification.Channel]
			l.mu.Unlock()
			if handle != nil {
				l.guard(ctx, notification.Channel, func() { handle(ctx, notification.Payload) })
			}
		case ctx.Err() != nil:
			return true, ctx.Err()
		case errors.Is(err, context.DeadlineExceeded) && !conn.IsClosed():
			// Silence. Either nothing was notified, or the connection is
			// gone and nobody said so.
			pingCtx, cancelPing := context.WithTimeout(ctx, listenCheckTimeout)
			err := conn.Ping(pingCtx)
			cancelPing()
			if err != nil {
				return true, fmt.Errorf("the connection does not answer: %w", err)
			}
		default:
			return true, err
		}
	}
}

// guard runs fn, and turns a panic into a log line: the listener is one
// goroutine for every channel.
func (l *Listener) guard(ctx context.Context, what string, fn func()) {
	defer func() {
		if recovered := recover(); recovered != nil {
			l.logger.ErrorContext(ctx, "postgres listener: a handler panicked",
				slog.String("handler", what), slog.Any("panic", recovered), slog.String("stack", string(debug.Stack())))
		}
	}()
	fn()
}
