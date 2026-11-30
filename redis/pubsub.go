package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"

	goredis "github.com/redis/go-redis/v9"
)

// Publish sends message, as JSON, to every process subscribed to channel at
// this moment. A process that is not connected right now never gets it: use
// it for what can be lost (drop a local cache entry, wake a waiting loop), and
// a job or an event for what cannot.
func Publish(ctx context.Context, client goredis.UniversalClient, channel string, message any) error {
	raw, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("redis: publish to %s: encode: %w", channel, err)
	}
	if err := client.Publish(ctx, channel, raw).Err(); err != nil {
		return fmt.Errorf("redis: publish to %s: %w", channel, err)
	}
	return nil
}

// Subscriber delivers the messages of one channel to a function, in this
// process. It is a lifecycle.Server: it starts and stops with the application.
type Subscriber struct {
	client  goredis.UniversalClient
	logger  *slog.Logger
	channel string
	handle  func(ctx context.Context, raw []byte) error

	// mu guards the fields below, which Start sets and Stop reads from
	// another goroutine.
	mu      sync.Mutex
	stopped bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// Subscribe returns a Subscriber that calls handle with each message
// published to channel, decoded into T. Every replica that subscribes gets
// every message; a message that does not decode is logged and dropped.
//
// handle is called for one message at a time, so a slow one delays the next.
// The connection is kept open and reopened when it drops; what was published
// while it was down is lost.
//
//	invalidations := redis.Subscribe(client, logger, "users.changed", func(ctx context.Context, id string) {
//	    local.Delete(id)
//	})
//	app := lifecycle.New(lifecycle.WithServer(srv, invalidations))
func Subscribe[T any](client goredis.UniversalClient, logger *slog.Logger, channel string, handle func(ctx context.Context, message T)) *Subscriber {
	return &Subscriber{
		client:  client,
		logger:  logger,
		channel: channel,
		handle: func(ctx context.Context, raw []byte) error {
			var message T
			if err := json.Unmarshal(raw, &message); err != nil {
				return err
			}
			handle(ctx, message)
			return nil
		},
	}
}

// Start subscribes and delivers messages until Stop is called or ctx is
// canceled. It returns an error when the first subscription fails.
func (s *Subscriber) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan struct{})
	defer close(done)

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.cancel, s.done = cancel, done
	s.mu.Unlock()

	pubsub := s.client.Subscribe(ctx, s.channel)
	defer func() { _ = pubsub.Close() }()

	// Wait for the server to confirm, so a server that refuses the
	// subscription fails the start and not the first message.
	if _, err := pubsub.Receive(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("redis: subscribe to %s: %w", s.channel, err)
	}

	messages := pubsub.Channel()
	for {
		select {
		case <-ctx.Done():
			return nil
		case message, open := <-messages:
			if !open {
				return nil
			}
			s.deliver(ctx, message.Payload)
		}
	}
}

// deliver calls the handler with one message. A panic in it is logged and the
// subscription goes on.
func (s *Subscriber) deliver(ctx context.Context, payload string) {
	defer func() {
		if v := recover(); v != nil {
			s.logger.ErrorContext(ctx, "subscriber panicked",
				slog.String("channel", s.channel), slog.Any("panic", v), slog.String("stack", string(debug.Stack())))
		}
	}()

	if err := s.handle(ctx, []byte(payload)); err != nil {
		s.logger.WarnContext(ctx, "message dropped: it does not decode",
			slog.String("channel", s.channel), slog.Any("error", err))
	}
}

// Stop ends the subscription and waits for the message being handled, within
// ctx's deadline.
func (s *Subscriber) Stop(ctx context.Context) error {
	s.mu.Lock()
	s.stopped = true
	cancel, done := s.cancel, s.done
	s.mu.Unlock()

	if cancel == nil {
		return nil
	}
	cancel()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errors.Join(fmt.Errorf("redis: stop the subscriber of %s", s.channel), ctx.Err())
	}
}
