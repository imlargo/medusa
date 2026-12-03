package ws

import "github.com/imlargo/medusa/apperr"

var (
	// ErrNotConnected: no replica holds a connection under the key, or the
	// connection closed before the message was written to it.
	ErrNotConnected = apperr.FailedPrecondition("ws.not_connected", "the other end is not connected")

	// ErrNoReply: the message reached the connection, and no reply came
	// back in time. The other end may still have acted on it.
	ErrNoReply = apperr.New(apperr.KindUnavailable, "ws.no_reply", "the other end did not answer in time")

	// ErrDraining: the replica is shutting down and opens no connection.
	// The client connects again and reaches another one.
	ErrDraining = apperr.New(apperr.KindUnavailable, "ws.draining", "the server is restarting: connect again")
)
