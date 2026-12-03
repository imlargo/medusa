package ws

import (
	"context"
	"time"
)

// Backplane is what the hubs of several replicas share: a registry that says
// who holds the connection of a key, and a channel per replica. The redis
// battery's Backplane is one; wstest has one in memory for tests.
//
// The registry and the channels are two things. A holder is an opaque
// string the hub makes up for one connection: an implementation stores it
// and compares it, and never reads it. A replica is the name of one hub's
// channel. Every method is safe for concurrent use.
type Backplane interface {
	// Claim records holder as the one that holds the connection of key
	// for ttl, whoever held it before, and returns that previous holder,
	// or "".
	Claim(ctx context.Context, key, holder string, ttl time.Duration) (previous string, err error)

	// Renew extends the claim of holder on key by ttl, and takes the key
	// when nobody holds it. held is false when another holder does.
	Renew(ctx context.Context, key, holder string, ttl time.Duration) (held bool, err error)

	// Release removes the claim on key if holder still holds it, and
	// only then.
	Release(ctx context.Context, key, holder string) error

	// Locate returns the holder of the connection of key.
	Locate(ctx context.Context, key string) (holder string, found bool, err error)

	// Publish sends payload to the channel of replica. Nothing is kept
	// for a replica that is not subscribed at that moment.
	Publish(ctx context.Context, replica string, payload []byte) error

	// Subscribe calls handle with each payload published to replica, one
	// at a time, until stop is called. It returns once the subscription
	// is in place, which is all ctx bounds: the subscription outlives
	// it. stop waits for the handle that is running.
	Subscribe(ctx context.Context, replica string, handle func(payload []byte)) (stop func(), err error)
}

// What one hub tells another.
const (
	// kindDeliver asks the replica that holds a connection to write to it.
	kindDeliver = "deliver"
	// kindResult answers a kindDeliver.
	kindResult = "result"
	// kindClose tells a replica to close a connection it holds: the key
	// was opened again somewhere else, or the application asked.
	kindClose = "close"
)

// Why a delivery did not end with a reply.
const (
	failureNotConnected = "not_connected"
	failureNoReply      = "no_reply"
	failureInternal     = "internal"
)

// envelope is a message between two hubs.
type envelope struct {
	Kind string `json:"kind"`
	// ID pairs a result with its delivery.
	ID string `json:"id,omitempty"`
	// From is the replica to answer.
	From string `json:"from,omitempty"`
	Key  string `json:"key,omitempty"`
	// Correlation is the id the application waits for a reply under, and
	// empty when it waits for none.
	Correlation string `json:"correlation,omitempty"`
	Data        []byte `json:"data,omitempty"`
	// Timeout is how long the sender still waits, in milliseconds. A
	// duration and not a time: the clocks of two replicas differ.
	Timeout int64  `json:"timeout,omitempty"`
	Failure string `json:"failure,omitempty"`
	// Holder names the connection a kindClose is for, so that one that
	// arrives late does not close the connection that came after.
	Holder string `json:"holder,omitempty"`
	// Code and Reason are what a kindClose closes the connection with.
	Code   int    `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
}
