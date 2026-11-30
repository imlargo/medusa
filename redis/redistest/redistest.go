// Package redistest gives tests a Redis client.
//
// Tests share one server, so each takes a prefix of its own from [Prefix]
// for its keys and channels and never reads another test's:
//
//	func TestCache(t *testing.T) {
//	    client := redistest.New(t)
//	    cache := redis.NewCache[string](client, logger, redistest.Prefix(t), time.Minute)
//	    // ...
//	}
//
// Without TEST_REDIS_URL the test is skipped. Set REQUIRE_REDIS_TESTS=1 in CI
// so a missing server fails the run instead of skipping it silently.
package redistest

import (
	"context"
	"crypto/rand"
	"os"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/imlargo/medusa/redis"
)

const (
	// EnvURL points at a Redis server the tests may write to, for example
	// redis://localhost:6379.
	EnvURL = "TEST_REDIS_URL"

	// EnvRequire, set to 1, turns a missing EnvURL into a failure instead of
	// a skip.
	EnvRequire = "REQUIRE_REDIS_TESTS"

	connectTimeout = 10 * time.Second
)

// New returns a client for the server at TEST_REDIS_URL, closed when the test
// ends.
func New(t testing.TB) *goredis.Client {
	t.Helper()

	serverURL := os.Getenv(EnvURL)
	if serverURL == "" {
		if os.Getenv(EnvRequire) == "1" {
			t.Fatalf("%s is not set and %s=1 requires Redis tests to run", EnvURL, EnvRequire)
		}
		t.Skipf("set %s to run Redis tests", EnvURL)
	}

	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()

	client, err := redis.Open(ctx, serverURL)
	if err != nil {
		t.Fatalf("connect to the test Redis: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	return client
}

// Prefix returns a prefix no other test uses, for the keys and channels of
// one test.
func Prefix(t testing.TB) string {
	t.Helper()
	return "test:" + rand.Text()
}
