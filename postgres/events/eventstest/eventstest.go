// Package eventstest is for tests of code that publishes events or reacts
// to them. It reads what was published and delivers an event when the test
// says so, next to queuetest, which runs each subscriber's job:
//
//	// ...the write under test, which publishes account.registered...
//
//	published := eventstest.Published[account.Registered](t, pool, account.EventRegistered)
//	if len(published) != 1 || published[0].Data.UserID != created.ID {
//	    t.Fatalf("published %+v, want one event for the new user", published)
//	}
//
//	eventstest.Dispatch(t, worker) // one job per subscriber
//	if err := queuetest.RunNext(t, worker, account.SubscriberWelcome); err != nil {
//	    t.Fatalf("the welcome subscriber failed: %v", err)
//	}
//
// The worker is the one the subscribers were attached to
// (events.Subscribers.Attach), and is never started.
package eventstest

import (
	"encoding/json"
	"testing"

	"github.com/imlargo/medusa/postgres"
	"github.com/imlargo/medusa/postgres/events"
	"github.com/imlargo/medusa/postgres/events/internal/wire"
	"github.com/imlargo/medusa/postgres/queue"
	"github.com/imlargo/medusa/postgres/queue/queuetest"
)

// Published returns the events named name that were published and not yet
// handed to their subscribers, in the order a worker would hand them over
// (the order they were published in, unless one was published with a
// priority or a delay), with their data decoded into T.
// It fails the test on data that does not decode into T.
//
// Call it with the pool after the code under test returned, or with the
// transaction's connection to see what an open transaction has published.
func Published[T any](t testing.TB, conn postgres.Conn, name string) []events.Event[T] {
	t.Helper()

	var published []events.Event[T]
	for _, envelope := range queuetest.Enqueued[wire.Envelope](t, conn, wire.DispatchKind) {
		if envelope.Name != name {
			continue
		}
		var data T
		if err := json.Unmarshal(envelope.Data, &data); err != nil {
			t.Fatalf("eventstest: the data of a %s event does not decode into %T: %v\n%s", name, data, err, envelope.Data)
		}
		published = append(published, events.Event[T]{ID: envelope.ID, Name: envelope.Name, PublishedAt: envelope.PublishedAt, Data: data})
	}
	return published
}

// Dispatch hands the next published event, whatever its name, to the
// subscribers attached to worker, as a running worker would: each of them
// now has a job of its own, named after the subscriber, for
// queuetest.RunNext to run. An event nobody subscribes to ends there. A
// test that published two events calls it twice.
//
// It fails the test when no published event is waiting, or when handing it
// over fails.
func Dispatch(t testing.TB, worker *queue.Worker) {
	t.Helper()

	// A published event is a job of this kind until it is handed over.
	if err := queuetest.RunNext(t, worker, wire.DispatchKind); err != nil {
		t.Fatalf("eventstest: hand the next event to its subscribers: %v", err)
	}
}
