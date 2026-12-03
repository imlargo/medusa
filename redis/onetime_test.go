package redis_test

import (
	"sync"
	"testing"
	"time"

	"github.com/imlargo/medusa/redis"
	"github.com/imlargo/medusa/redis/redistest"
)

func TestOneTimeGivesAValueOnce(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	prefix := redistest.Prefix(t)
	store := redis.NewOneTime(client, prefix)
	ctx := t.Context()

	if _, found, err := store.Take(ctx, "ticket"); err != nil || found {
		t.Fatalf("Take() of a key that was never put = found %v, %v", found, err)
	}

	if err := store.Put(ctx, "ticket", []byte(`{"subject":"42"}`), time.Minute); err != nil {
		t.Fatalf("Put() = %v", err)
	}
	// Another store on the same server, as another replica has, sees it; one
	// with another prefix does not.
	if _, found, _ := redis.NewOneTime(client, prefix+"-other").Take(ctx, "ticket"); found {
		t.Error("a store with another prefix took the value")
	}
	value, found, err := redis.NewOneTime(client, prefix).Take(ctx, "ticket")
	if err != nil || !found || string(value) != `{"subject":"42"}` {
		t.Fatalf("Take() = %q, %v, %v, want the value that was put", value, found, err)
	}
	if _, found, err := store.Take(ctx, "ticket"); err != nil || found {
		t.Errorf("Take() of a taken key = found %v, %v, want it gone", found, err)
	}
}

func TestOneTimeValuesExpire(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	store := redis.NewOneTime(client, redistest.Prefix(t))
	ctx := t.Context()

	if err := store.Put(ctx, "ticket", []byte("v"), 50*time.Millisecond); err != nil {
		t.Fatalf("Put() = %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, found, err := store.Take(ctx, "ticket"); err != nil || found {
		t.Errorf("Take() after the ttl = found %v, %v, want it expired", found, err)
	}

	// A value with no end would stay forever when nobody takes it.
	for _, ttl := range []time.Duration{0, -time.Second} {
		if err := store.Put(ctx, "forever", []byte("v"), ttl); err == nil {
			t.Errorf("Put() with a ttl of %s = nil, want an error", ttl)
		}
	}
	if _, found, _ := store.Take(ctx, "forever"); found {
		t.Error("a value was stored without a ttl")
	}
}

func TestOneTimeGivesAValueToOneOfTwoReaders(t *testing.T) {
	t.Parallel()
	client := redistest.New(t)
	store := redis.NewOneTime(client, redistest.Prefix(t))
	ctx := t.Context()

	if err := store.Put(ctx, "ticket", []byte("v"), time.Minute); err != nil {
		t.Fatalf("Put() = %v", err)
	}

	const readers = 16
	found := make(chan bool, readers)
	var start sync.WaitGroup
	start.Add(1)
	for range readers {
		go func() {
			start.Wait()
			_, ok, err := store.Take(ctx, "ticket")
			if err != nil {
				t.Errorf("Take() = %v", err)
			}
			found <- ok
		}()
	}
	start.Done()

	taken := 0
	for range readers {
		if <-found {
			taken++
		}
	}
	if taken != 1 {
		t.Errorf("%d readers took the value, want 1", taken)
	}
}

func TestNewOneTimeNeedsAPrefix(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Error("NewOneTime with an empty prefix did not panic")
		}
	}()
	redis.NewOneTime(nil, "")
}
