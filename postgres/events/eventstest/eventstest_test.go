package eventstest_test

import (
	"context"
	"testing"
	"testing/fstest"

	"github.com/imlargo/medusa/postgres/events"
	"github.com/imlargo/medusa/postgres/events/eventstest"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/postgres/queue/queuetest"
)

var noMigrations = fstest.MapFS{"00001_init.sql": {Data: []byte("-- +goose Up\nSELECT 1;\n")}}

type postPublished struct {
	PostID int `json:"post_id"`
}

const (
	eventPublished  = "posting.post_published"
	subscriberTrack = "analytics.track_post"
	subscriberCount = "billing.count_post"
)

// A published event is read back, handed to its subscribers, and each
// subscriber's job is run, with nothing running in the background.
func TestAnEventIsFollowedFromPublishToItsSubscribers(t *testing.T) {
	t.Parallel()
	pool := pgtest.New(t, noMigrations)
	ctx := t.Context()
	if err := queue.Install(ctx, pool); err != nil {
		t.Fatalf("install the queue: %v", err)
	}
	jobs := queue.New(pool)

	var tracked, counted []events.Event[postPublished]
	subscribers := events.NewSubscribers(jobs)
	events.Subscribe(subscribers, eventPublished, subscriberTrack, func(_ context.Context, event events.Event[postPublished]) error {
		tracked = append(tracked, event)
		return nil
	})
	events.Subscribe(subscribers, eventPublished, subscriberCount, func(_ context.Context, event events.Event[postPublished]) error {
		counted = append(counted, event)
		return nil
	})
	worker := jobs.Worker(nil, queue.Queues{queue.DefaultQueue: 1})
	subscribers.Attach(worker)

	if got := eventstest.Published[postPublished](t, pool, eventPublished); len(got) != 0 {
		t.Fatalf("Published() before anything was published = %+v", got)
	}

	id, err := events.Publish(ctx, jobs, eventPublished, postPublished{PostID: 7})
	if err != nil {
		t.Fatalf("Publish() = %v", err)
	}
	if _, err := events.Publish(ctx, jobs, "posting.post_deleted", postPublished{PostID: 8}); err != nil {
		t.Fatalf("Publish() = %v", err)
	}

	published := eventstest.Published[postPublished](t, pool, eventPublished)
	if len(published) != 1 || published[0].ID != id || published[0].Name != eventPublished || published[0].Data.PostID != 7 || published[0].PublishedAt.IsZero() {
		t.Fatalf("Published() = %+v, want the one event of that name, as it was published", published)
	}

	eventstest.Dispatch(t, worker)
	if got := eventstest.Published[postPublished](t, pool, eventPublished); len(got) != 0 {
		t.Errorf("Published() after Dispatch = %+v, want nothing left to hand over", got)
	}
	if len(tracked)+len(counted) != 0 {
		t.Fatal("a subscriber ran before its job was run")
	}

	for _, subscriber := range []string{subscriberTrack, subscriberCount} {
		if err := queuetest.RunNext(t, worker, subscriber); err != nil {
			t.Fatalf("RunNext(%s) = %v", subscriber, err)
		}
	}
	if len(tracked) != 1 || len(counted) != 1 || tracked[0].ID != id || counted[0].Data.PostID != 7 {
		t.Errorf("subscribers received %+v and %+v, want the event once each", tracked, counted)
	}

	// The second event has no subscribers: handing it over ends it.
	eventstest.Dispatch(t, worker)
	if got := queuetest.Enqueued[struct{}](t, pool, subscriberTrack); len(got) != 0 {
		t.Errorf("an event of another name reached a subscriber: %d jobs", len(got))
	}
}
