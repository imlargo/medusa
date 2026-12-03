package redis_test

import (
	"testing"
	"time"

	"github.com/imlargo/medusa/redis"
	"github.com/imlargo/medusa/redis/redistest"
)

func TestBackplaneSaysWhichReplicaHoldsAKey(t *testing.T) {
	plane := redis.NewBackplane(redistest.New(t), redistest.Prefix(t))
	ctx := t.Context()

	if _, found, err := plane.Locate(ctx, "ada"); err != nil || found {
		t.Fatalf("Locate before any claim = found %v, %v, want not found", found, err)
	}

	previous, err := plane.Claim(ctx, "ada", "one", time.Minute)
	if err != nil || previous != "" {
		t.Fatalf("the first Claim = %q, %v, want no previous holder", previous, err)
	}
	if replica, found, err := plane.Locate(ctx, "ada"); err != nil || !found || replica != "one" {
		t.Fatalf("Locate = %q, %v, %v, want one", replica, found, err)
	}

	// Whoever claims takes the key, and hears who had it.
	previous, err = plane.Claim(ctx, "ada", "two", time.Minute)
	if err != nil || previous != "one" {
		t.Fatalf("the second Claim = %q, %v, want one as the previous holder", previous, err)
	}

	// The replica that lost the key neither keeps it nor removes it.
	if held, err := plane.Renew(ctx, "ada", "one", time.Minute); err != nil || held {
		t.Fatalf("Renew by the replica that lost the key = %v, %v, want false", held, err)
	}
	if err := plane.Release(ctx, "ada", "one"); err != nil {
		t.Fatalf("Release by the replica that lost the key: %v", err)
	}
	if replica, _, _ := plane.Locate(ctx, "ada"); replica != "two" {
		t.Fatalf("after the loser's Renew and Release the key is held by %q, want two", replica)
	}

	if held, err := plane.Renew(ctx, "ada", "two", time.Minute); err != nil || !held {
		t.Fatalf("Renew by the holder = %v, %v, want true", held, err)
	}
	if err := plane.Release(ctx, "ada", "two"); err != nil {
		t.Fatalf("Release by the holder: %v", err)
	}
	if _, found, _ := plane.Locate(ctx, "ada"); found {
		t.Fatal("the key is still held after its holder released it")
	}

	// A key nobody holds, as after its claim ran out, is taken by a renewal.
	if held, err := plane.Renew(ctx, "ada", "one", time.Minute); err != nil || !held {
		t.Fatalf("Renew of a key nobody holds = %v, %v, want true", held, err)
	}
	if replica, _, _ := plane.Locate(ctx, "ada"); replica != "one" {
		t.Fatalf("after the renewal the key is held by %q, want one", replica)
	}
}

func TestBackplaneClaimsExpire(t *testing.T) {
	plane := redis.NewBackplane(redistest.New(t), redistest.Prefix(t))
	ctx := t.Context()

	if _, err := plane.Claim(ctx, "ada", "one", 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, found, err := plane.Locate(ctx, "ada")
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the claim did not expire")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := plane.Claim(ctx, "ada", "one", 0); err == nil {
		t.Error("a claim that never expires was accepted")
	}
	if _, err := plane.Renew(ctx, "ada", "one", 0); err == nil {
		t.Error("a renewal that never expires was accepted")
	}
}

func TestBackplaneDeliversToTheReplicaPublishedTo(t *testing.T) {
	plane := redis.NewBackplane(redistest.New(t), redistest.Prefix(t))
	ctx := t.Context()

	one, two := make(chan string, 4), make(chan string, 4)
	stopOne, err := plane.Subscribe(ctx, "one", func(payload []byte) { one <- string(payload) })
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	stopTwo, err := plane.Subscribe(ctx, "two", func(payload []byte) { two <- string(payload) })
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(stopTwo)

	if err := plane.Publish(ctx, "one", []byte("for one")); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := plane.Publish(ctx, "nobody", []byte("for nobody")); err != nil {
		t.Fatalf("Publish to a replica nobody is: %v", err)
	}

	select {
	case got := <-one:
		if got != "for one" {
			t.Errorf("one got %q, want its message", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("one got nothing")
	}
	select {
	case got := <-two:
		t.Errorf("two got %q, which was not published to it", got)
	case <-time.After(50 * time.Millisecond):
	}

	// After stop nothing is delivered, and stopping twice is safe.
	stopOne()
	stopOne()
	if err := plane.Publish(ctx, "one", []byte("too late")); err != nil {
		t.Fatalf("Publish after stop: %v", err)
	}
	select {
	case got := <-one:
		t.Errorf("one got %q after it stopped", got)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestNewBackplaneNeedsAPrefix(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("NewBackplane with an empty prefix did not panic")
		}
	}()
	redis.NewBackplane(nil, "")
}
