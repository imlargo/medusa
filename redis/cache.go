package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Cache keeps values of one type in Redis as JSON, each for the same time.
//
//	users := redis.NewCache[User](client, logger, "users", 5*time.Minute)
//	user, err := users.Remember(ctx, id, func(ctx context.Context) (User, error) {
//	    return repository.Get(ctx, id)
//	})
//
// A cache is an optimization: nothing is only in it. Delete a key when its
// source changes, or readers see the old value until it expires.
type Cache[T any] struct {
	client goredis.UniversalClient
	logger *slog.Logger
	prefix string
	ttl    time.Duration

	// mu guards loading, the loads in flight in this process, by key.
	mu      sync.Mutex
	loading map[string]*load[T]
}

// load is one call to a Remember loader, shared by the callers that arrived
// while it ran.
type load[T any] struct {
	done  chan struct{}
	value T
	err   error
}

// NewCache returns a cache whose keys are stored as "<prefix>:<key>" and
// expire after ttl. The prefix keeps two caches, or two applications on one
// server, from reading each other's keys. It panics on an empty prefix or a
// ttl that is not positive, which are wiring mistakes.
func NewCache[T any](client goredis.UniversalClient, logger *slog.Logger, prefix string, ttl time.Duration) *Cache[T] {
	if prefix == "" {
		panic("redis: NewCache needs a prefix")
	}
	if ttl <= 0 {
		panic("redis: NewCache needs a positive ttl")
	}
	return &Cache[T]{client: client, logger: logger, prefix: prefix, ttl: ttl, loading: map[string]*load[T]{}}
}

func (c *Cache[T]) key(key string) string { return c.prefix + ":" + key }

// Get returns the value stored under key, and false when there is none. A
// stored value that no longer decodes into T, after a deploy changed the
// type, counts as none.
func (c *Cache[T]) Get(ctx context.Context, key string) (value T, found bool, err error) {
	raw, err := c.client.Get(ctx, c.key(key)).Bytes()
	if errors.Is(err, goredis.Nil) {
		return value, false, nil
	}
	if err != nil {
		return value, false, fmt.Errorf("redis: cache get %s: %w", c.key(key), err)
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		var zero T
		return zero, false, nil
	}
	return value, true, nil
}

// Set stores value under key until the cache's ttl passes.
func (c *Cache[T]) Set(ctx context.Context, key string, value T) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("redis: cache set %s: encode: %w", c.key(key), err)
	}
	if err := c.client.Set(ctx, c.key(key), raw, c.ttl).Err(); err != nil {
		return fmt.Errorf("redis: cache set %s: %w", c.key(key), err)
	}
	return nil
}

// Delete removes keys. Removing one that is not there is not an error.
func (c *Cache[T]) Delete(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	full := make([]string, len(keys))
	for i, key := range keys {
		full[i] = c.key(key)
	}
	if err := c.client.Del(ctx, full...).Err(); err != nil {
		return fmt.Errorf("redis: cache delete: %w", err)
	}
	return nil
}

// Remember returns the value stored under key, or calls loader, stores what
// it returns and returns it. Callers of one process that miss the same key
// at the same time share one call to loader; each replica makes its own.
//
// Redis being down does not fail it: the value comes from loader and the
// failure is logged. An error of loader is returned and nothing is stored.
func (c *Cache[T]) Remember(ctx context.Context, key string, loader func(ctx context.Context) (T, error)) (T, error) {
	value, found, err := c.Get(ctx, key)
	if err != nil {
		c.logger.WarnContext(ctx, "cache read failed: loading from the source", slog.Any("error", err))
	}
	if found {
		return value, nil
	}

	for {
		c.mu.Lock()
		running, shared := c.loading[key]
		if !shared {
			running = &load[T]{done: make(chan struct{})}
			c.loading[key] = running
		}
		c.mu.Unlock()

		if !shared {
			return c.load(ctx, key, running, loader)
		}

		select {
		case <-running.done:
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
		// The caller that was loading gave up, and this one has not: load
		// again and not fail for another caller's deadline.
		if isContextError(running.err) && ctx.Err() == nil {
			continue
		}
		return running.value, running.err
	}
}

// load runs loader for every caller waiting on running, and stores the value.
func (c *Cache[T]) load(ctx context.Context, key string, running *load[T], loader func(ctx context.Context) (T, error)) (T, error) {
	// Also on a panic of loader: the waiting callers must not wait forever.
	finished := false
	defer func() {
		if !finished {
			running.err = errors.New("redis: the cache loader panicked")
		}
		c.mu.Lock()
		delete(c.loading, key)
		c.mu.Unlock()
		close(running.done)
	}()

	running.value, running.err = loader(ctx)
	finished = true
	if running.err != nil {
		return running.value, running.err
	}

	if err := c.Set(ctx, key, running.value); err != nil {
		c.logger.WarnContext(ctx, "cache write failed: the value is not cached", slog.Any("error", err))
	}
	return running.value, nil
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
