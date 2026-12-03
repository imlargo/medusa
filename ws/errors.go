package ws

import (
	"errors"

	"github.com/imlargo/medusa/apperr"
)

var (
	// ErrNotConnected: nobody holds a connection under the key, or the
	// connection closed before the message was written to it.
	ErrNotConnected = apperr.FailedPrecondition("ws.not_connected", "the other end is not connected")

	// ErrNoReply: nothing came back in time. The message may have been
	// written to the connection and acted on, or lost on the way to a
	// replica that died: the caller cannot tell which.
	ErrNoReply = apperr.New(apperr.KindUnavailable, "ws.no_reply", "the other end did not answer in time")

	// ErrDraining: the replica is shutting down and opens no connection.
	// The client connects again and reaches another one.
	ErrDraining = apperr.New(apperr.KindUnavailable, "ws.draining", "the server is restarting: connect again")

	// ErrUnavailable: the backplane could not be asked where the
	// connection is, or could not carry the message to it. The cause is
	// in the log.
	ErrUnavailable = apperr.New(apperr.KindUnavailable, "ws.unavailable", "connections on other servers cannot be reached right now")

	// ErrIDInUse: a Request is already waiting on the connection under
	// the same id. It is a bug of the caller: an id is used once per
	// connection.
	ErrIDInUse = errors.New("ws: a request is already waiting under this id")
)
