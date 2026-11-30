package redis_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imlargo/medusa/redis"
	"github.com/imlargo/medusa/redis/redistest"
)

var quiet = slog.New(slog.DiscardHandler)

func TestOpenRefusesAURLItCannotUse(t *testing.T) {
	const password = "s3cret-pass"

	tests := []struct {
		name string
		url  string
	}{
		{"not a URL", "redis://user:" + password + "@host:6379/%zz"},
		{"another scheme", "https://user:" + password + "@host"},
		{"no host", "redis://user:" + password + "@"},
		{"a path that is not a database", "redis://user:" + password + "@host:6379/cache"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := redis.Open(t.Context(), tt.url)
			if err == nil {
				t.Fatal("Open returned no error")
			}
			if strings.Contains(err.Error(), password) {
				t.Errorf("the error quotes the password: %v", err)
			}
		})
	}
}

func TestOpenFailsWhenTheServerDoesNotAnswer(t *testing.T) {
	const password = "s3cret-pass"

	// A port nothing listens on.
	_, err := redis.Open(t.Context(), "redis://user:"+password+"@127.0.0.1:1", redis.WithTimeouts(time.Second, time.Second, time.Second))
	if err == nil {
		t.Fatal("Open returned no error")
	}
	if strings.Contains(err.Error(), password) {
		t.Errorf("the error quotes the password: %v", err)
	}
}

func TestOpenSelectsTheDatabaseOfTheURL(t *testing.T) {
	base := os.Getenv(redistest.EnvURL)
	redistest.New(t) // skips, or fails, without a server

	ctx := t.Context()
	key := redistest.Prefix(t)

	inThree, err := redis.Open(ctx, strings.TrimRight(base, "/")+"/3")
	if err != nil {
		t.Fatalf("Open(/3) = %v", err)
	}
	defer func() { _ = inThree.Close() }()
	inFour, err := redis.Open(ctx, strings.TrimRight(base, "/")+"/3", redis.WithDB(4))
	if err != nil {
		t.Fatalf("Open(/3, WithDB(4)) = %v", err)
	}
	defer func() { _ = inFour.Close() }()

	if err := inThree.Set(ctx, key, "x", time.Minute).Err(); err != nil {
		t.Fatalf("Set = %v", err)
	}
	if n, err := inThree.Exists(ctx, key).Result(); err != nil || n != 1 {
		t.Errorf("the key in database 3 = %d, %v, want it there", n, err)
	}
	if n, err := inFour.Exists(ctx, key).Result(); err != nil || n != 0 {
		t.Errorf("the key in database 4 = %d, %v, want none: WithDB wins over the URL", n, err)
	}

	if err := redis.Check(inThree)(ctx); err != nil {
		t.Errorf("Check() = %v", err)
	}
}

func TestCheckFailsOnAClosedClient(t *testing.T) {
	client := redistest.New(t)
	_ = client.Close()

	if err := redis.Check(client)(t.Context()); err == nil {
		t.Error("Check() on a closed client = nil, want an error")
	}
}

type profile struct {
	Name string `json:"name"`
	Age  int    `json:"age"`
}

func TestCacheStoresAndForgets(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	ctx := t.Context()
	cache := redis.NewCache[profile](client, quiet, redistest.Prefix(t), time.Minute)

	if _, found, err := cache.Get(ctx, "ada"); err != nil || found {
		t.Fatalf("Get() of a missing key = %v, %v, want not found", found, err)
	}

	if err := cache.Set(ctx, "ada", profile{Name: "Ada", Age: 36}); err != nil {
		t.Fatalf("Set() = %v", err)
	}
	got, found, err := cache.Get(ctx, "ada")
	if err != nil || !found || got != (profile{Name: "Ada", Age: 36}) {
		t.Errorf("Get() = %+v, %v, %v, want the stored profile", got, found, err)
	}

	if err := cache.Delete(ctx, "ada", "never-set"); err != nil {
		t.Fatalf("Delete() = %v", err)
	}
	if _, found, _ := cache.Get(ctx, "ada"); found {
		t.Error("Get() after Delete found the key")
	}
}

func TestCacheKeysExpireAndCarryThePrefix(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	ctx := t.Context()
	prefix := redistest.Prefix(t)

	if err := redis.NewCache[string](client, quiet, prefix, time.Hour).Set(ctx, "k", "v"); err != nil {
		t.Fatalf("Set() = %v", err)
	}

	ttl, err := client.TTL(ctx, prefix+":k").Result()
	if err != nil || ttl <= 0 || ttl > time.Hour {
		t.Errorf("TTL of %s:k = %v, %v, want within the hour", prefix, ttl, err)
	}

	// Another cache with another prefix does not see it.
	if _, found, _ := redis.NewCache[string](client, quiet, redistest.Prefix(t), time.Hour).Get(ctx, "k"); found {
		t.Error("a cache with another prefix found the key")
	}
}

func TestCacheTreatsAValueOfAnotherShapeAsMissing(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	ctx := t.Context()
	prefix := redistest.Prefix(t)

	if err := redis.NewCache[string](client, quiet, prefix, time.Minute).Set(ctx, "k", "text"); err != nil {
		t.Fatalf("Set() = %v", err)
	}

	asProfile := redis.NewCache[profile](client, quiet, prefix, time.Minute)
	if _, found, err := asProfile.Get(ctx, "k"); err != nil || found {
		t.Fatalf("Get() of a value of another type = %v, %v, want not found", found, err)
	}

	got, err := asProfile.Remember(ctx, "k", func(context.Context) (profile, error) { return profile{Name: "Ada"}, nil })
	if err != nil || got.Name != "Ada" {
		t.Errorf("Remember() = %+v, %v, want the loaded profile", got, err)
	}
	if got, found, _ := asProfile.Get(ctx, "k"); !found || got.Name != "Ada" {
		t.Errorf("Get() after Remember = %+v, %v, want the loaded profile stored", got, found)
	}
}

func TestRememberLoadsOnceAndThenReadsTheCache(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	ctx := t.Context()
	cache := redis.NewCache[int](client, quiet, redistest.Prefix(t), time.Minute)

	var loads atomic.Int32
	loader := func(context.Context) (int, error) { return int(loads.Add(1)), nil }

	for range 3 {
		got, err := cache.Remember(ctx, "k", loader)
		if err != nil || got != 1 {
			t.Fatalf("Remember() = %d, %v, want 1", got, err)
		}
	}
	if loads.Load() != 1 {
		t.Errorf("the loader ran %d times, want 1", loads.Load())
	}
}

func TestRememberSharesOneLoadBetweenConcurrentCallers(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	ctx := t.Context()
	cache := redis.NewCache[int](client, quiet, redistest.Prefix(t), time.Minute)

	const callers = 8
	var (
		loads   atomic.Int32
		waiting sync.WaitGroup
		release = make(chan struct{})
		results = make(chan int, callers)
	)
	loader := func(context.Context) (int, error) {
		loads.Add(1)
		<-release
		return 42, nil
	}

	for range callers {
		waiting.Go(func() {
			got, err := cache.Remember(ctx, "k", loader)
			if err != nil {
				t.Errorf("Remember() = %v", err)
			}
			results <- got
		})
	}

	// Let every caller miss the cache and reach the shared load.
	deadline := time.Now().Add(5 * time.Second)
	for loads.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	waiting.Wait()
	close(results)

	for got := range results {
		if got != 42 {
			t.Errorf("a caller got %d, want 42", got)
		}
	}
	if loads.Load() != 1 {
		t.Errorf("the loader ran %d times for %d concurrent callers, want 1", loads.Load(), callers)
	}
}

func TestRememberReturnsTheLoadersErrorAndStoresNothing(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	ctx := t.Context()
	cache := redis.NewCache[int](client, quiet, redistest.Prefix(t), time.Minute)

	errSource := errors.New("the source is down")
	if _, err := cache.Remember(ctx, "k", func(context.Context) (int, error) { return 0, errSource }); !errors.Is(err, errSource) {
		t.Fatalf("Remember() = %v, want the loader's error", err)
	}
	if _, found, _ := cache.Get(ctx, "k"); found {
		t.Error("a failed load was stored")
	}

	// The next call loads again.
	if got, err := cache.Remember(ctx, "k", func(context.Context) (int, error) { return 7, nil }); err != nil || got != 7 {
		t.Errorf("Remember() after a failed load = %d, %v, want 7", got, err)
	}
}

func TestRememberAnswersFromTheSourceWhenRedisIsDown(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	cache := redis.NewCache[int](client, quiet, redistest.Prefix(t), time.Minute)
	_ = client.Close()

	got, err := cache.Remember(t.Context(), "k", func(context.Context) (int, error) { return 7, nil })
	if err != nil || got != 7 {
		t.Errorf("Remember() with Redis down = %d, %v, want the loaded 7", got, err)
	}
}

func TestSubscribersOfEveryReplicaGetAPublishedMessage(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	channel := redistest.Prefix(t)

	type invalidation struct {
		ID string `json:"id"`
	}

	const replicas = 2
	received := make(chan string, 64)
	subscribers := make([]*redis.Subscriber, replicas)
	for i := range subscribers {
		subscribers[i] = redis.Subscribe(client, quiet, channel, func(_ context.Context, message invalidation) {
			received <- message.ID
		})
	}

	var running sync.WaitGroup
	for _, subscriber := range subscribers {
		running.Go(func() {
			if err := subscriber.Start(context.Background()); err != nil {
				t.Errorf("Start() = %v", err)
			}
		})
	}

	// A message published before a subscription exists is lost, so publish
	// until both replicas have answered.
	got := 0
	deadline := time.After(10 * time.Second)
	for got < replicas {
		if err := redis.Publish(t.Context(), client, channel, invalidation{ID: "user-1"}); err != nil {
			t.Fatalf("Publish() = %v", err)
		}
		// A message that does not decode is dropped and the next one arrives.
		if err := client.Publish(t.Context(), channel, "not json").Err(); err != nil {
			t.Fatalf("publish a malformed message: %v", err)
		}

		select {
		case id := <-received:
			if id != "user-1" {
				t.Fatalf("received %q, want user-1", id)
			}
			got++
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatalf("%d of %d subscribers received the message", got, replicas)
		}
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, subscriber := range subscribers {
		if err := subscriber.Stop(stopCtx); err != nil {
			t.Errorf("Stop() = %v", err)
		}
	}
	running.Wait()
}

func TestASubscriberSurvivesAPanicInItsHandler(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	channel := redistest.Prefix(t)

	received := make(chan int, 64)
	subscriber := redis.Subscribe(client, quiet, channel, func(_ context.Context, n int) {
		if n == 0 {
			panic("boom")
		}
		received <- n
	})

	var running sync.WaitGroup
	running.Go(func() {
		if err := subscriber.Start(context.Background()); err != nil {
			t.Errorf("Start() = %v", err)
		}
	})

	deadline := time.After(10 * time.Second)
	delivered := false
	for !delivered {
		for _, n := range []int{0, 1} {
			if err := redis.Publish(t.Context(), client, channel, n); err != nil {
				t.Fatalf("Publish() = %v", err)
			}
		}
		select {
		case <-received:
			delivered = true
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatal("no message arrived after the handler panicked")
		}
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := subscriber.Stop(stopCtx); err != nil {
		t.Errorf("Stop() = %v", err)
	}
	running.Wait()
}

func TestStopBeforeStartMakesStartReturn(t *testing.T) {
	client := redistest.New(t)
	subscriber := redis.Subscribe(client, quiet, redistest.Prefix(t), func(context.Context, string) {})

	if err := subscriber.Stop(t.Context()); err != nil {
		t.Fatalf("Stop() = %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- subscriber.Start(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start() after Stop = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start() after Stop did not return")
	}
}
