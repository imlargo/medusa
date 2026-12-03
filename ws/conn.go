package ws

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Conn is one open websocket, held by this replica. The function given to
// [Hub.Serve] reads from it; anything may write to it.
type Conn struct {
	key string
	// holder names this connection in the backplane's registry.
	holder string
	hub    *Hub
	sock   *websocket.Conn

	cancel context.CancelCauseFunc
	shut   sync.Once
	// done is closed when the connection is gone, to wake whoever waits
	// for a reply from it.
	done chan struct{}

	mu      sync.Mutex
	waiting map[string]chan []byte
}

// Key is the key the connection was opened under.
func (c *Conn) Key() string { return c.key }

// Read returns the next message the client sent. It fails once the
// connection is closed, by either end: return its error from the function
// given to Serve. Only one goroutine reads at a time.
//
// Canceling ctx closes the connection.
func (c *Conn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	return c.sock.Read(ctx)
}

// Write sends one message to the client. It is safe to call from several
// goroutines. A write that is canceled, or that the client does not take
// within the hub's write timeout, closes the connection: a client that
// stopped reading is not waited for.
func (c *Conn) Write(ctx context.Context, kind websocket.MessageType, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, c.hub.writeTimeout)
	defer cancel()
	return c.sock.Write(ctx, kind, data)
}

// Resolve hands reply to the [Hub.Request] that waits for it under id, on
// whichever replica it was made. The reading loop calls it when the client
// answers a request. It reports whether a request was waiting: false for an
// id nobody sent, or whose request already gave up.
func (c *Conn) Resolve(id string, reply []byte) bool {
	c.mu.Lock()
	waiter, ok := c.waiting[id]
	if ok {
		delete(c.waiting, id)
	}
	c.mu.Unlock()

	if !ok {
		return false
	}
	// Buffered, and taken out of the map above: this is the only send.
	waiter <- reply
	return true
}

// Close closes the connection with a status code and a reason the client
// reads. The function given to Serve then sees its Read fail.
func (c *Conn) Close(code websocket.StatusCode, reason string) {
	c.close(code, reason, errClosedHere)
}

// call writes data and, when id is not empty, waits for the reply the
// reading loop resolves under it.
func (c *Conn) call(ctx context.Context, id string, data []byte) ([]byte, error) {
	var waiter chan []byte
	if id != "" {
		waiter = make(chan []byte, 1)

		c.mu.Lock()
		if _, taken := c.waiting[id]; taken {
			c.mu.Unlock()
			return nil, fmt.Errorf("%w: %q on %s", ErrIDInUse, id, c.key)
		}
		c.waiting[id] = waiter
		c.mu.Unlock()

		defer func() {
			c.mu.Lock()
			// Not a later request that took the id after this one was
			// resolved.
			if c.waiting[id] == waiter {
				delete(c.waiting, id)
			}
			c.mu.Unlock()
		}()
	}

	// The caller going away must not close the socket, which a canceled
	// write does: the write has its own deadline.
	if err := c.Write(context.WithoutCancel(ctx), websocket.MessageText, data); err != nil {
		return nil, ErrNotConnected.WithCause(err)
	}
	if waiter == nil {
		return nil, nil
	}

	select {
	case reply := <-waiter:
		return reply, nil
	case <-c.done:
		return nil, ErrNotConnected
	case <-ctx.Done():
		return nil, gaveUp(ctx)
	}
}

// gaveUp is the error of a request whose context ended before its answer
// came. A caller that went away is not a connection that did not answer.
func gaveUp(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("ws: the request was canceled before its answer came: %w", ctx.Err())
	}
	return ErrNoReply.WithCause(context.Cause(ctx))
}

// cut ends the connection without waiting for the client: canceling the
// context of the serving function closes the socket under its Read.
func (c *Conn) cut(cause error) {
	c.cancel(cause)
}

// close ends the connection once, with the closing handshake, and then
// cancels the context of the function that serves it. Later calls wait for
// the first and change nothing.
func (c *Conn) close(code websocket.StatusCode, reason string, cause error) {
	c.shut.Do(func() {
		// An error here is a connection that is already gone.
		_ = c.sock.Close(code, reason)
		c.cancel(cause)
	})
}

// keepAlive pings the client until ctx ends. A client that does not answer
// is gone without having said so, and its connection is dropped.
func (c *Conn) keepAlive(ctx context.Context) {
	ticker := time.NewTicker(c.hub.pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		pingCtx, cancel := context.WithTimeout(ctx, c.hub.pingInterval)
		err := c.sock.Ping(pingCtx)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				_ = c.sock.CloseNow()
			}
			return
		}
	}
}
