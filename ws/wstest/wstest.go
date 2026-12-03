// Package wstest gives tests a backplane in memory, so that several hubs in
// one process reach each other's connections as replicas do.
//
//	plane := wstest.NewBackplane()
//	one := ws.NewHub(logger, ws.WithBackplane(plane))
//	two := ws.NewHub(logger, ws.WithBackplane(plane))
package wstest

import (
	"context"
	"sync"
	"time"
)

// Backplane is a ws.Backplane kept in memory. Its claims do not expire:
// [Backplane.Expire] removes one, as a lifetime that ran out would.
type Backplane struct {
	mu          sync.Mutex
	holders     map[string]string
	subscribers map[string]chan []byte
}

// NewBackplane returns an empty backplane.
func NewBackplane() *Backplane {
	return &Backplane{
		holders:     make(map[string]string),
		subscribers: make(map[string]chan []byte),
	}
}

// Claim records replica as the holder of key and returns the one before.
func (b *Backplane) Claim(_ context.Context, key, replica string, _ time.Duration) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	previous := b.holders[key]
	b.holders[key] = replica
	return previous, nil
}

// Renew keeps the claim of replica, or takes a key nobody holds.
func (b *Backplane) Renew(_ context.Context, key, replica string, _ time.Duration) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	holder, held := b.holders[key]
	if held && holder != replica {
		return false, nil
	}
	b.holders[key] = replica
	return true, nil
}

// Release removes the claim on key if replica holds it.
func (b *Backplane) Release(_ context.Context, key, replica string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.holders[key] == replica {
		delete(b.holders, key)
	}
	return nil
}

// Locate returns the replica that holds key.
func (b *Backplane) Locate(_ context.Context, key string) (string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	replica, found := b.holders[key]
	return replica, found, nil
}

// Expire removes the claim on key, whoever holds it.
func (b *Backplane) Expire(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.holders, key)
}

// Publish hands payload to the subscriber of replica. With none, or with
// one that has fallen far behind, the payload is dropped.
func (b *Backplane) Publish(_ context.Context, replica string, payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if messages, subscribed := b.subscribers[replica]; subscribed {
		select {
		case messages <- append([]byte(nil), payload...):
		default:
		}
	}
	return nil
}

// Subscribe calls handle with each payload published to replica until stop
// is called.
func (b *Backplane) Subscribe(_ context.Context, replica string, handle func(payload []byte)) (func(), error) {
	messages := make(chan []byte, 256)
	b.mu.Lock()
	b.subscribers[replica] = messages
	b.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for payload := range messages {
			handle(payload)
		}
	}()

	return sync.OnceFunc(func() {
		b.mu.Lock()
		delete(b.subscribers, replica)
		// Closed under the lock Publish sends under: no send follows.
		close(messages)
		b.mu.Unlock()
		<-done
	}), nil
}
