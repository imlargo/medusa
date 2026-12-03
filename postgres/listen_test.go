package postgres_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/pgtest"
)

// startListener runs l until the test ends, and waits until it listens.
func startListener(t *testing.T, pool *pgxpool.Pool, handle map[string]func(ctx context.Context, payload string), opts ...postgres.ListenerOption) (subscriptions *atomic.Int64) {
	t.Helper()

	subscriptions = &atomic.Int64{}
	opts = append(opts, postgres.WithOnListening(func(context.Context) { subscriptions.Add(1) }))
	l := postgres.NewListener(pool, slog.New(slog.DiscardHandler), opts...)
	for channel, fn := range handle {
		l.Handle(channel, fn)
	}

	done := make(chan error, 1)
	go func() { done <- l.Start(context.Background()) }()
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := l.Stop(stopCtx); err != nil {
			t.Errorf("Stop() = %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("Start() = %v, want nil after Stop", err)
		}
	})

	within(t, "the listener to subscribe", func() bool { return subscriptions.Load() == 1 })
	return subscriptions
}

func within(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func receive(t *testing.T, from <-chan string) string {
	t.Helper()
	select {
	case payload := <-from:
		return payload
	case <-time.After(10 * time.Second):
		t.Fatal("no notification arrived")
		return ""
	}
}

func TestAListenerReceivesWhatIsNotifiedOnItsChannels(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()

	orders, mixed := make(chan string, 4), make(chan string, 4)
	startListener(t, pool, map[string]func(context.Context, string){
		"orders": func(_ context.Context, payload string) { orders <- payload },
		// A name with capitals is not the name Postgres folds it to.
		"Mixed.Case": func(_ context.Context, payload string) { mixed <- payload },
	})

	if err := postgres.Notify(ctx, pool, "orders", "42"); err != nil {
		t.Fatalf("Notify() = %v", err)
	}
	if got := receive(t, orders); got != "42" {
		t.Errorf("orders received %q, want 42", got)
	}

	if err := postgres.Notify(ctx, pool, "Mixed.Case", strings.Repeat("x", postgres.MaxNotifyPayload)); err != nil {
		t.Fatalf("Notify() of the longest payload = %v", err)
	}
	if got := receive(t, mixed); len(got) != postgres.MaxNotifyPayload {
		t.Errorf("Mixed.Case received %d bytes, want %d", len(got), postgres.MaxNotifyPayload)
	}

	// Nobody handles this one, and the listener is none the worse.
	if err := postgres.Notify(ctx, pool, "nobody", "x"); err != nil {
		t.Fatalf("Notify() = %v", err)
	}
	if err := postgres.Notify(ctx, pool, "orders", "43"); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, orders); got != "43" {
		t.Errorf("orders received %q, want 43", got)
	}
}

// A notification is part of its transaction: sent at the commit, never
// after a rollback.
func TestANotificationFollowsItsTransaction(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()

	orders := make(chan string, 4)
	startListener(t, pool, map[string]func(context.Context, string){
		"orders": func(_ context.Context, payload string) { orders <- payload },
	})

	rolledBack := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if err := postgres.Notify(ctx, postgres.ConnFrom(ctx, pool), "orders", "rolled back"); err != nil {
			return err
		}
		return context.Canceled
	})
	if rolledBack == nil {
		t.Fatal("Transact() = nil, want the error that rolls it back")
	}

	err := postgres.Transact(ctx, pool, func(ctx context.Context) error {
		if err := postgres.Notify(ctx, postgres.ConnFrom(ctx, pool), "orders", "committed"); err != nil {
			return err
		}
		select {
		case early := <-orders:
			t.Errorf("received %q before the commit", early)
		case <-time.After(100 * time.Millisecond):
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Transact() = %v", err)
	}
	if got := receive(t, orders); got != "committed" {
		t.Errorf("received %q, want only what was committed", got)
	}
}

// The server ends the listener's connection. It connects again, says so,
// and receives what is notified from then on.
func TestAListenerSubscribesAgainWhenItsConnectionDrops(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()

	orders := make(chan string, 4)
	subscriptions := startListener(t, pool, map[string]func(context.Context, string){
		"orders": func(_ context.Context, payload string) { orders <- payload },
	})

	var ended int
	err := pool.QueryRow(ctx, `
		SELECT count(*) FROM (
		    SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		    WHERE datname = current_database() AND pid <> pg_backend_pid() AND query LIKE 'LISTEN %'
		) AS ended`).Scan(&ended)
	if err != nil || ended != 1 {
		t.Fatalf("ended %d connections, %v, want the listener's", ended, err)
	}

	within(t, "the listener to subscribe again", func() bool { return subscriptions.Load() == 2 })
	if err := postgres.Notify(ctx, pool, "orders", "after"); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, orders); got != "after" {
		t.Errorf("received %q, want what was notified after the reconnection", got)
	}
}

// One handler that panics does not end the listener for the others.
func TestAHandlerThatPanicsDoesNotStopTheListener(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)
	ctx := t.Context()

	orders := make(chan string, 4)
	startListener(t, pool, map[string]func(context.Context, string){
		"broken": func(context.Context, string) { panic("a bug in a handler") },
		"orders": func(_ context.Context, payload string) { orders <- payload },
	})

	if err := postgres.Notify(ctx, pool, "broken", ""); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Notify(ctx, pool, "orders", "still here"); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, orders); got != "still here" {
		t.Errorf("received %q, want the notification after the panic", got)
	}
}

// A pool behind PgBouncer cannot listen: the listener is given a way to
// reach the database itself.
func TestAListenerConnectsTheWayItIsTold(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)

	var dialed atomic.Int64
	orders := make(chan string, 1)
	startListener(t, pool, map[string]func(context.Context, string){
		"orders": func(_ context.Context, payload string) { orders <- payload },
	}, postgres.WithListenerConnect(func(ctx context.Context) (*pgx.Conn, error) {
		dialed.Add(1)
		return pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	}))

	if err := postgres.Notify(t.Context(), pool, "orders", "direct"); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, orders); got != "direct" || dialed.Load() != 1 {
		t.Errorf("received %q over %d connections of its own, want direct over one", got, dialed.Load())
	}
}

func TestNotifyRefusesWhatPostgresWouldNotTake(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, notes)

	for name, send := range map[string]func() error{
		"no channel":         func() error { return postgres.Notify(t.Context(), pool, "", "x") },
		"a channel too long": func() error { return postgres.Notify(t.Context(), pool, strings.Repeat("c", 64), "x") },
		"a payload too long": func() error {
			return postgres.Notify(t.Context(), pool, "orders", strings.Repeat("x", postgres.MaxNotifyPayload+1))
		},
	} {
		if err := send(); err == nil {
			t.Errorf("Notify() with %s = nil, want an error", name)
		}
	}
}

func TestAListenerIsWiredBeforeItStarts(t *testing.T) {
	t.Parallel()

	panics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", name)
			}
		}()
		fn()
	}
	handler := func(context.Context, string) {}

	panics("a listener with no way to the database", func() { postgres.NewListener(nil, nil) })

	// Never called: the listener is stopped before it starts.
	l := postgres.NewListener(nil, nil, postgres.WithListenerConnect(func(context.Context) (*pgx.Conn, error) {
		return nil, errors.New("not reached")
	}))
	l.Handle("orders", handler)
	panics("a second handler for a channel", func() { l.Handle("orders", handler) })
	panics("a channel without a name", func() { l.Handle("", handler) })
	panics("a channel too long", func() { l.Handle(strings.Repeat("c", 64), handler) })

	// Stopped before it started, Start returns at once.
	if err := l.Stop(t.Context()); err != nil {
		t.Fatalf("Stop() before Start = %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- l.Start(t.Context()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start() after Stop = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start() after Stop did not return")
	}
	panics("a handler after Start", func() { l.Handle("late", handler) })
	if err := l.Start(t.Context()); err == nil {
		t.Error("a second Start() = nil, want an error")
	}
}
