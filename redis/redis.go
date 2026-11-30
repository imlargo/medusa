// Package redis is what an API needs from Redis: a client opened from a URL
// and checked, a typed cache, and messages between the replicas of a service.
//
//	client, err := redis.Open(ctx, cfg.RedisURL)
//	healthService.Register("redis", redis.Check(client))
//
// The client is go-redis's own, so everything it does is available, and
// libraries that take one (a rate limiter backend, an event log) take this one.
package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Client defaults.
const (
	DefaultPoolSize = 10

	DefaultDialTimeout  = 5 * time.Second
	DefaultReadTimeout  = 3 * time.Second
	DefaultWriteTimeout = 3 * time.Second

	// pingTimeout bounds the connectivity check Open makes.
	pingTimeout = 5 * time.Second

	schemePlain = "redis"
	schemeTLS   = "rediss"
)

type config struct {
	db       int
	dbSet    bool
	poolSize int

	dialTimeout  time.Duration
	readTimeout  time.Duration
	writeTimeout time.Duration
}

// Option configures Open.
type Option func(*config)

// WithDB selects the logical database, over the one in the URL's path.
func WithDB(db int) Option {
	return func(c *config) { c.db, c.dbSet = db, true }
}

// WithPoolSize caps the connections of the pool, DefaultPoolSize when not
// set. A blocking command holds one for as long as it blocks.
func WithPoolSize(n int) Option {
	return func(c *config) { c.poolSize = n }
}

// WithTimeouts replaces the dial, read and write timeouts.
func WithTimeouts(dial, read, write time.Duration) Option {
	return func(c *config) { c.dialTimeout, c.readTimeout, c.writeTimeout = dial, read, write }
}

// Open returns a client for the server at rawURL, after checking that it
// answers:
//
//	redis://user:password@host:6379/0
//	rediss://user:password@host:6379/0   TLS, certificate verified
//
// The path is the logical database, 0 when absent. No error quotes the URL,
// which carries the password. Close the client when the process stops.
func Open(ctx context.Context, rawURL string, opts ...Option) (*goredis.Client, error) {
	cfg := config{
		poolSize:     DefaultPoolSize,
		dialTimeout:  DefaultDialTimeout,
		readTimeout:  DefaultReadTimeout,
		writeTimeout: DefaultWriteTimeout,
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("redis: the URL is not a valid URL")
	}
	if parsed.Scheme != schemePlain && parsed.Scheme != schemeTLS {
		return nil, errors.New("redis: the URL must start with redis:// or rediss://")
	}
	if parsed.Hostname() == "" {
		return nil, errors.New("redis: the URL has no host")
	}

	host := parsed.Host
	if parsed.Port() == "" {
		host += ":6379"
	}

	db := 0
	if path := strings.Trim(parsed.Path, "/"); path != "" {
		if db, err = strconv.Atoi(path); err != nil || db < 0 {
			return nil, errors.New("redis: the path of the URL is not a database number")
		}
	}
	if cfg.dbSet {
		db = cfg.db
	}

	password, _ := parsed.User.Password()
	options := &goredis.Options{
		Addr:     host,
		Username: parsed.User.Username(),
		Password: password,
		DB:       db,

		PoolSize:     cfg.poolSize,
		DialTimeout:  cfg.dialTimeout,
		ReadTimeout:  cfg.readTimeout,
		WriteTimeout: cfg.writeTimeout,
	}
	if parsed.Scheme == schemeTLS {
		// The zero configuration verifies the certificate against the system
		// roots, which is why the scheme was chosen.
		options.TLSConfig = &tls.Config{ServerName: parsed.Hostname(), MinVersion: tls.VersionTLS12}
	}

	client := goredis.NewClient(options)

	pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		// The client is not returned: close it, or its pool leaks.
		_ = client.Close()
		return nil, fmt.Errorf("redis: connect to %s: %w", host, err)
	}

	return client, nil
}

// Check returns a health check that pings the server, for
// health.Service.Register.
func Check(client goredis.UniversalClient) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		if err := client.Ping(ctx).Err(); err != nil {
			return fmt.Errorf("redis: ping: %w", err)
		}
		return nil
	}
}
