package bootstrap

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/sse"

	"github.com/imlargo/medusa/redis/redistest"

	"github.com/imlargo/medusa/app/internal/events"
)

// newReplica is the API as one replica runs it, with its events in the Redis
// stream at key.
func newReplica(t *testing.T, key string) *Container {
	t.Helper()
	client := redistest.New(t)

	log, err := newEventLog(t.Context(), client, key, nil)
	if err != nil {
		t.Fatalf("open the event log: %v", err)
	}
	t.Cleanup(func() { _ = log.Close() })

	return newTestContainer(t, func(c *Container) {
		c.Events = sse.NewBroker("events", log)
		c.Handlers.Events = events.NewHandler(c.Events, c.EventsLifecycle, c.JWT)
	})
}

// An event published on one replica reaches a client whose stream is open on
// another: the two share nothing but Redis.
func TestAnEventPublishedOnOneReplicaReachesAClientOfAnother(t *testing.T) {
	key := redistest.Prefix(t)
	publisher := newReplica(t, key)
	streamer := newReplica(t, key)

	const userID = 7
	token, err := publisher.JWT.Sign(userID, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("sign a token: %v", err)
	}

	server := httptest.NewServer(newRouter(streamer))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/v1/events", nil)
	if err != nil {
		t.Fatalf("build the stream request: %v", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req) //nolint:gosec // G704: the URL is the test's own server
	if err != nil {
		t.Fatalf("open the stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open the stream = %d, want 200", resp.StatusCode)
	}

	received := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "from-the-other-replica") {
				close(received)
				return
			}
		}
	}()

	// The stream delivers what is published after it attached, so publish
	// until it answers.
	publish := newRouter(publisher)
	for {
		pub := httptest.NewRequest(http.MethodPost, "/v1/events/publish", strings.NewReader(`{"event":"ping","data":"from-the-other-replica"}`))
		pub.Header.Set("Content-Type", "application/json")
		pub.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		publish.ServeHTTP(rec, pub)
		if rec.Code != http.StatusCreated {
			t.Fatalf("publish = %d %s, want 201", rec.Code, rec.Body)
		}

		select {
		case <-received:
			cancel()
			drainCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = streamer.EventsLifecycle.Shutdown(drainCtx)
			return
		case <-ctx.Done():
			t.Fatal("the event published on one replica never reached the stream of the other")
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Two replicas built from the same configuration report their demand to the
// same counter in Redis, which is what lets them split one quota.
func TestReplicasShareTheirRateLimitCounters(t *testing.T) {
	client := redistest.New(t)
	ctx := t.Context()

	const secret = "a secret every replica is deployed with"
	for range 2 {
		lim, err := buildRateLimiter(rateLimiterConfig(), nil, client, secret)
		if err != nil {
			t.Fatalf("build the rate limiter: %v", err)
		}
		defer func() { _ = lim.Close() }()

		// Past the share of its quota a replica starts coordinating at.
		for range 60 {
			r := httptest.NewRequest(http.MethodGet, "/v1/events", nil)
			r.RemoteAddr = "203.0.113.9:1"
			lim.CheckRequest(r)
		}
	}

	// Each replica reports at its next sync, a second apart by default.
	deadline := time.Now().Add(15 * time.Second)
	for {
		keys, err := client.Keys(ctx, rateLimitKeyPrefix+":*").Result()
		if err != nil {
			t.Fatalf("list the rate limit keys: %v", err)
		}
		if len(keys) == 1 {
			nodes, err := client.HLen(ctx, keys[0]).Result()
			if err != nil {
				t.Fatalf("read %s: %v", keys[0], err)
			}
			if nodes == 2 {
				return
			}
		}
		if len(keys) > 1 {
			t.Fatalf("the replicas wrote %d counters for one caller, want one they share: %v", len(keys), keys)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the replicas did not both report to one counter in Redis: keys %v", keys)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestTheClusterKeyIsDerivedNotTheSecretItself(t *testing.T) {
	const secret = "a secret every replica is deployed with"

	key := rateLimiterClusterKey(secret)
	if key == secret || strings.Contains(key, secret) {
		t.Error("the cluster key carries the signing secret")
	}
	if key != rateLimiterClusterKey(secret) {
		t.Error("two replicas with one secret derive different cluster keys")
	}
	if key == rateLimiterClusterKey(secret+"x") {
		t.Error("two secrets derive one cluster key")
	}
}
