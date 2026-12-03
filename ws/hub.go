// Package ws serves websockets that every replica can reach.
//
// A [Hub] holds the connections opened on its replica, each under a key the
// application chooses: the user, the device, the call. Code on any replica
// writes to a connection by its key ([Hub.Send]) or asks it something and
// waits for the answer ([Hub.Request]); the hub finds the replica that holds
// the socket through a [Backplane] and routes the reply back. Without a
// backplane a hub reaches its own connections only, which is all one replica
// needs.
//
//	hub := ws.NewHub(logger, ws.WithBackplane(redis.NewBackplane(client, "sockets")))
//
//	router.GET("/v1/agents/socket", func(c *gin.Context) {
//	    agent, err := authenticate(c.Request) // before the upgrade
//	    if err != nil {
//	        medusa.AbortWithError(c, err)
//	        return
//	    }
//	    hub.Serve(c.Writer, c.Request, "agent:"+agent.ID, func(ctx context.Context, conn *ws.Conn) error {
//	        for {
//	            _, data, err := conn.Read(ctx)
//	            if err != nil {
//	                return err
//	            }
//	            // ...a reply to a request: conn.Resolve(id, data)
//	        }
//	    })
//	})
//
// The hub is a lifecycle.Server, and [Hub.Drain] goes in a stop hook that
// runs before the HTTP server stops, with the time it may take:
//
//	lifecycle.New(
//	    lifecycle.WithServer(server, hub),
//	    lifecycle.WithOnStop(func(ctx context.Context) error {
//	        ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
//	        defer cancel()
//	        return hub.Drain(ctx)
//	    }),
//	)
//
// What travels on a connection is the application's: the hub moves bytes and
// never reads them. A key has one connection. Opening another under the same
// key, on any replica, closes the one before with [StatusReplaced].
//
// A message is written at most once. One sent while its connection moves or
// its replica dies is lost, and the caller hears [ErrNotConnected] or
// [ErrNoReply]: what must not be lost is a job that sends it again.
package ws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/imlargo/medusa/httperr"
)

// StatusReplaced is the status a connection is closed with when another one
// was opened under its key. The client that reads it does not reconnect: it
// would close the newer connection in turn.
const StatusReplaced websocket.StatusCode = 4000

// The reasons sent with the statuses the hub closes a connection with.
const (
	reasonReplaced  = "replaced"
	reasonReconnect = "reconnect"
)

const (
	// DefaultPingInterval is how often a hub pings a connection, and how
	// long it waits for the answer before dropping it.
	DefaultPingInterval = 30 * time.Second

	// DefaultRequestTimeout bounds Send and Request when their context
	// has no deadline.
	DefaultRequestTimeout = 10 * time.Second

	// DefaultReadLimit is the largest message a client may send, in bytes.
	DefaultReadLimit = 64 << 10

	defaultWriteTimeout = 10 * time.Second
	// defaultClaimTTL is how long a claim lasts without being renewed, and
	// so how long the connections of a replica that died still look open.
	defaultClaimTTL = 60 * time.Second
	// backplaneTimeout bounds one call to the backplane made outside a
	// caller's context.
	backplaneTimeout = 5 * time.Second
)

// Causes the context of a serving function is canceled with.
var (
	errClosedHere = errors.New("ws: the connection was closed by the application")
	errReplaced   = errors.New("ws: another connection was opened under the key")
	errDrained    = errors.New("ws: the hub is draining")
	errServed     = errors.New("ws: the serving function returned")
)

// Hub holds the websocket connections of this replica and reaches those of
// the others. Build one with [NewHub]; it is safe for concurrent use.
type Hub struct {
	logger    *slog.Logger
	backplane Backplane
	// replica names this hub on the backplane.
	replica string

	origins        []string
	pingInterval   time.Duration
	writeTimeout   time.Duration
	requestTimeout time.Duration
	claimTTL       time.Duration
	readLimit      int64

	mu       sync.Mutex
	conns    map[string]*Conn
	draining bool
	// opening holds the keys a connection is being opened under, each with
	// a channel closed when it is done.
	opening map[string]chan struct{}
	// pending holds the requests that wait for another replica's result.
	pending map[string]chan envelope
	// run is the context of the work done for other replicas, set while
	// the hub is started.
	run context.Context
	// listening is closed once the hub hears the other replicas.
	listening chan struct{}
	listen    sync.Once

	stopped bool
	cancel  context.CancelFunc
	done    chan struct{}

	// serving counts the Serve calls in progress, and the closes they
	// start.
	serving sync.WaitGroup
	// work counts the goroutines that handle what the backplane delivers.
	work sync.WaitGroup
}

// Option configures a Hub.
type Option func(*Hub)

// WithBackplane makes the hub's connections reachable from the other
// replicas that share b, and theirs from this one.
func WithBackplane(b Backplane) Option {
	return func(h *Hub) { h.backplane = b }
}

// WithOrigins lists the origins whose pages may open a connection, besides
// the host the request is sent to. A pattern is a host ("app.example.com",
// "*.example.com") or, to fix the scheme too, an origin as a browser sends
// it ("https://app.example.com"). A browser sends the Origin header with
// every websocket and sends its cookies too, so a hub that trusts cookies
// must not accept every origin.
func WithOrigins(patterns ...string) Option {
	return func(h *Hub) { h.origins = append(h.origins, patterns...) }
}

// WithPingInterval sets how often a connection is pinged. A connection that
// does not answer a ping within the interval is dropped.
func WithPingInterval(d time.Duration) Option {
	return func(h *Hub) {
		if d > 0 {
			h.pingInterval = d
		}
	}
}

// WithRequestTimeout bounds Send and Request when their context has no
// deadline.
func WithRequestTimeout(d time.Duration) Option {
	return func(h *Hub) {
		if d > 0 {
			h.requestTimeout = d
		}
	}
}

// WithReadLimit sets the largest message a client may send, in bytes. A
// larger one closes the connection.
func WithReadLimit(bytes int64) Option {
	return func(h *Hub) {
		if bytes > 0 {
			h.readLimit = bytes
		}
	}
}

// NewHub returns a hub with no connections.
func NewHub(logger *slog.Logger, opts ...Option) *Hub {
	h := &Hub{
		logger:         logger,
		replica:        newID(),
		pingInterval:   DefaultPingInterval,
		writeTimeout:   defaultWriteTimeout,
		requestTimeout: DefaultRequestTimeout,
		claimTTL:       defaultClaimTTL,
		readLimit:      DefaultReadLimit,
		conns:          make(map[string]*Conn),
		opening:        make(map[string]chan struct{}),
		pending:        make(map[string]chan envelope),
		listening:      make(chan struct{}),
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// Serve upgrades the request to a websocket and serves it under key until
// handle returns, then closes it. Authenticate the caller before calling
// it: after the upgrade there is no status to refuse with.
//
// handle reads the connection in a loop and returns the error of the Read
// that failed. It has to keep reading even when it expects nothing: pings
// are only answered, and a close is only seen, while a Read is waiting. So
// work that takes longer than the ping interval goes to another goroutine,
// or the connection is dropped as one that stopped answering. Its context
// carries the values of the request's and none of its deadline; it is
// canceled once the connection is closed.
//
// Serve writes the response itself. A hub that is draining answers 503
// [ErrDraining]; a request that is not a websocket handshake, or whose
// Origin is not allowed, is refused by the upgrade.
func (h *Hub) Serve(w http.ResponseWriter, r *http.Request, key string, handle func(ctx context.Context, conn *Conn) error) {
	if key == "" {
		panic("ws: Serve needs a key")
	}

	if !h.enter() {
		_ = httperr.Write(w, httperr.NewProblem(ErrDraining))
		return
	}
	defer h.serving.Done()

	sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: h.origins})
	if err != nil {
		h.logger.WarnContext(r.Context(), "websocket refused", slog.String("key", key), slog.Any("error", err))
		return
	}
	sock.SetReadLimit(h.readLimit)

	// The connection outlives the request: a deadline a middleware put on
	// the request must not end it.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(r.Context()))
	conn := &Conn{
		key:     key,
		holder:  h.replica + holderSeparator + newID(),
		hub:     h,
		sock:    sock,
		cancel:  cancel,
		done:    make(chan struct{}),
		waiting: make(map[string]chan []byte),
	}

	if !h.open(ctx, conn) {
		close(conn.done)
		return
	}

	pinged := make(chan struct{})
	go func() {
		defer close(pinged)
		conn.keepAlive(ctx)
	}()

	// Deferred, so a handle that panics still leaves nothing behind. The
	// panic goes on to whoever recovers it for the request.
	served := errors.New("ws: the serving function panicked")
	defer func() {
		h.forget(ctx, conn)
		close(conn.done)
		code, reason := closeStatus(served)
		conn.close(code, reason, errServed)
		<-pinged
		h.report(ctx, conn, served)
	}()

	served = handle(ctx, conn)
}

// holderSeparator is between the replica and the connection in the name a
// connection has in the registry.
const holderSeparator = "/"

// replicaOf is the replica of a holder.
func replicaOf(holder string) string {
	replica, _, _ := strings.Cut(holder, holderSeparator)
	return replica
}

// enter counts a Serve call in, unless the hub is draining.
func (h *Hub) enter() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draining {
		return false
	}
	h.serving.Add(1)
	return true
}

// open makes conn the connection of its key, on the backplane and then
// here, and closes the one it replaces. It reports false, with conn closed,
// when the connection cannot be kept.
func (h *Hub) open(ctx context.Context, conn *Conn) bool {
	// One at a time per key. Two connections of one key that claimed in
	// one order and took their place in the other would leave the claim
	// with the one that was closed.
	defer h.reserve(conn.key)()

	// Claimed first: a connection that cannot be claimed must not cost
	// the key the one it has.
	displaced := ""
	if h.backplane != nil {
		claimCtx, cancel := context.WithTimeout(ctx, backplaneTimeout)
		defer cancel()

		var err error
		displaced, err = h.backplane.Claim(claimCtx, conn.key, conn.holder, h.claimTTL)
		if err != nil {
			// A connection the other replicas cannot find would look open
			// to its client and closed to everyone else.
			h.logger.ErrorContext(ctx, "websocket closed: its key could not be claimed",
				slog.String("key", conn.key), slog.Any("error", err))
			conn.close(websocket.StatusTryAgainLater, reasonReconnect, err)
			return false
		}
	}

	h.mu.Lock()
	if h.draining {
		h.mu.Unlock()
		h.release(ctx, conn)
		conn.close(websocket.StatusServiceRestart, reasonReconnect, errDrained)
		return false
	}
	previous := h.conns[conn.key]
	h.conns[conn.key] = conn
	h.mu.Unlock()

	if previous != nil {
		// Counted with the Serve that started it, which is still counted
		// in: Drain waits for both.
		h.serving.Go(func() { previous.close(StatusReplaced, reasonReplaced, errReplaced) })
	}
	if displaced != "" && replicaOf(displaced) != h.replica {
		h.tell(ctx, displaced, envelope{Kind: kindClose, Key: conn.key, Holder: displaced, Code: int(StatusReplaced), Reason: reasonReplaced})
	}
	return true
}

// reserve waits until no other connection is being opened under key, takes
// the key, and returns what gives it back.
func (h *Hub) reserve(key string) (free func()) {
	for {
		h.mu.Lock()
		busy, taken := h.opening[key]
		if !taken {
			mine := make(chan struct{})
			h.opening[key] = mine
			h.mu.Unlock()
			return func() {
				h.mu.Lock()
				delete(h.opening, key)
				h.mu.Unlock()
				close(mine)
			}
		}
		h.mu.Unlock()
		// Bounded: whoever holds it makes one call to the backplane,
		// which has a timeout.
		<-busy
	}
}

// tell publishes a message that nobody waits on to the replica of holder.
func (h *Hub) tell(ctx context.Context, holder string, message envelope) {
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), backplaneTimeout)
	defer cancel()
	if err := h.publish(publishCtx, replicaOf(holder), message); err != nil {
		// A replaced connection finds out at its next renewal.
		h.logger.WarnContext(ctx, "another replica was not told to close a websocket",
			slog.String("key", message.Key), slog.Any("error", err))
	}
}

// drop takes conn out of the connections of this replica, if it is still
// the one of its key.
func (h *Hub) drop(conn *Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[conn.key] == conn {
		delete(h.conns, conn.key)
	}
}

// forget removes a connection that ended, here and on the backplane.
func (h *Hub) forget(ctx context.Context, conn *Conn) {
	h.drop(conn)
	h.release(ctx, conn)
}

// release gives up the claim of conn. The claim names the connection, so
// this never removes the claim of the one that replaced it.
func (h *Hub) release(ctx context.Context, conn *Conn) {
	if h.backplane == nil {
		return
	}

	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), backplaneTimeout)
	defer cancel()
	if err := h.backplane.Release(releaseCtx, conn.key, conn.holder); err != nil {
		// The claim expires by itself.
		h.logger.WarnContext(ctx, "the key of a closed websocket was not released",
			slog.String("key", conn.key), slog.Any("error", err))
	}
}

// closeStatus is what a connection is closed with once its serving function
// returned err. It only matters when the connection is still open: a
// connection either end already closed keeps the status it was closed with.
func closeStatus(err error) (websocket.StatusCode, string) {
	if err == nil {
		return websocket.StatusNormalClosure, ""
	}
	return websocket.StatusInternalError, ""
}

// report logs how a connection ended when its serving function returned an
// error that is not a close. At debug level: a client that drops off the
// network without closing is an ordinary end.
func (h *Hub) report(ctx context.Context, conn *Conn, err error) {
	if err == nil || websocket.CloseStatus(err) != -1 || !errors.Is(context.Cause(ctx), errServed) {
		// Closed by the client, the hub or the application: the error is
		// the Read that the close ended.
		return
	}
	h.logger.DebugContext(ctx, "websocket ended with an error", slog.String("key", conn.key), slog.Any("error", err))
}

// Len is the number of connections this replica holds.
func (h *Hub) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns)
}

// Connected reports whether a connection is open under key, on any replica.
// A connection whose replica died still counts for up to a minute.
func (h *Hub) Connected(ctx context.Context, key string) (bool, error) {
	if h.local(key) != nil {
		return true, nil
	}
	if h.backplane == nil {
		return false, nil
	}
	_, found, err := h.backplane.Locate(ctx, key)
	if err != nil {
		return false, ErrUnavailable.WithCause(fmt.Errorf("locate %s: %w", key, err))
	}
	return found, nil
}

// Disconnect closes the connection open under key, on whichever replica
// holds it, with a status code and a reason its client reads: for a caller
// whose credential was revoked, or whose turn is over. With no connection
// under the key it does nothing.
//
// It is best effort. A connection on this replica is closed before it
// returns, which waits up to five seconds for a client that does not answer
// the close. One on another replica is closed a moment later, and not at
// all when the message to that replica is lost or the client connects
// again in between. So whatever must keep someone out is also checked when
// a connection is opened. code is a status a websocket may be closed with:
// 1000, or one of the application's own from 4000 to 4999.
func (h *Hub) Disconnect(ctx context.Context, key string, code websocket.StatusCode, reason string) error {
	if conn := h.local(key); conn != nil {
		conn.close(code, reason, errClosedHere)
		return nil
	}
	if h.backplane == nil {
		return nil
	}

	holder, found, err := h.backplane.Locate(ctx, key)
	if err != nil {
		return ErrUnavailable.WithCause(fmt.Errorf("locate %s: %w", key, err))
	}
	if !found || replicaOf(holder) == h.replica {
		return nil
	}
	if err := h.publish(ctx, replicaOf(holder), envelope{Kind: kindClose, Key: key, Holder: holder, Code: int(code), Reason: reason}); err != nil {
		return ErrUnavailable.WithCause(err)
	}
	return nil
}

// Send writes data, as a text message, to the connection open under key on
// whichever replica holds it. It returns once the message is written to the
// socket: [ErrNotConnected] when no connection is open under the key,
// [ErrNoReply] when the replica that holds it did not confirm in time, and
// [ErrUnavailable] when the backplane cannot be reached.
//
// A caller that goes away does not close the socket: a write that started
// is given the hub's own ten seconds, so Send can return that much after
// ctx ends.
func (h *Hub) Send(ctx context.Context, key string, data []byte) error {
	_, err := h.request(ctx, key, "", data)
	return err
}

// Request writes data to the connection open under key and waits for the
// client's reply: the bytes the reading loop passes to [Conn.Resolve] with
// the same id. The id is whatever the application's protocol pairs a reply
// with its request by, and data carries it. An id is used once per
// connection: a second request under an id that still waits fails with
// [ErrIDInUse], and one that reuses the id of a request that gave up would
// take the late reply of the first for its own.
//
// It fails with [ErrNotConnected] when no connection is open under the key
// or it closes while waiting, with [ErrNoReply] when the deadline of ctx
// passes first, with the error of ctx when ctx is canceled, and with
// [ErrUnavailable] when the backplane cannot be reached. Without a deadline
// in ctx it waits for the hub's request timeout.
func (h *Hub) Request(ctx context.Context, key, id string, data []byte) ([]byte, error) {
	if id == "" {
		return nil, errors.New("ws: Request needs the id its reply is resolved with")
	}
	return h.request(ctx, key, id, data)
}

func (h *Hub) request(ctx context.Context, key, id string, data []byte) ([]byte, error) {
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.requestTimeout)
		defer cancel()
	}

	if conn := h.local(key); conn != nil {
		return conn.call(ctx, id, data)
	}
	if h.backplane == nil {
		return nil, ErrNotConnected
	}
	return h.forward(ctx, key, id, data)
}

func (h *Hub) local(key string) *Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[key]
}

// forward hands a message to the replica that holds the connection and
// waits for its result.
func (h *Hub) forward(ctx context.Context, key, correlation string, data []byte) ([]byte, error) {
	// A hub that is starting listens in a moment; one that was never
	// started would wait for an answer it cannot hear.
	select {
	case <-h.listening:
	case <-ctx.Done():
		return nil, fmt.Errorf("ws: the hub is not started, so no other replica can answer it: %w", context.Cause(ctx))
	}

	holder, found, err := h.backplane.Locate(ctx, key)
	if err != nil {
		return nil, ErrUnavailable.WithCause(fmt.Errorf("locate %s: %w", key, err))
	}
	// A claim of this replica with no connection behind it is one that is
	// closing, or was just opened and is not listed yet.
	replica := replicaOf(holder)
	if !found || replica == h.replica {
		return nil, ErrNotConnected
	}

	id := newID()
	result := make(chan envelope, 1)
	h.mu.Lock()
	h.pending[id] = result
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
	}()

	deadline, _ := ctx.Deadline()
	err = h.publish(ctx, replica, envelope{
		Kind:        kindDeliver,
		ID:          id,
		From:        h.replica,
		Key:         key,
		Correlation: correlation,
		Data:        data,
		Timeout:     time.Until(deadline).Milliseconds(),
	})
	if err != nil {
		return nil, ErrUnavailable.WithCause(err)
	}

	select {
	case answer := <-result:
		switch answer.Failure {
		case "":
			return answer.Data, nil
		case failureNotConnected:
			return nil, ErrNotConnected
		case failureNoReply:
			return nil, ErrNoReply
		default:
			return nil, fmt.Errorf("ws: the replica that holds %s could not deliver the message", key)
		}
	case <-ctx.Done():
		return nil, gaveUp(ctx)
	}
}

func (h *Hub) publish(ctx context.Context, replica string, message envelope) error {
	raw, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("ws: encode a message for another replica: %w", err)
	}
	if err := h.backplane.Publish(ctx, replica, raw); err != nil {
		return fmt.Errorf("ws: publish to another replica: %w", err)
	}
	return nil
}

// receive handles one message from another replica. The backplane calls it
// for one message at a time, so what can wait gets its own goroutine.
func (h *Hub) receive(payload []byte) {
	var message envelope
	if err := json.Unmarshal(payload, &message); err != nil {
		h.logger.Warn("a message from another replica was dropped: it does not decode", slog.Any("error", err))
		return
	}

	switch message.Kind {
	case kindResult:
		h.mu.Lock()
		waiter := h.pending[message.ID]
		delete(h.pending, message.ID)
		h.mu.Unlock()
		if waiter != nil {
			waiter <- message
		}
	case kindDeliver:
		h.work.Go(func() { h.deliver(message) })
	case kindClose:
		h.work.Go(func() { h.closeFor(message) })
	default:
		h.logger.Warn("a message from another replica was dropped: its kind is unknown", slog.String("kind", message.Kind))
	}
}

// deliver writes a message another replica forwarded to the connection this
// one holds, and publishes the result back.
func (h *Hub) deliver(message envelope) {
	ctx, cancel := context.WithTimeout(h.running(), time.Duration(message.Timeout)*time.Millisecond)
	defer cancel()

	defer func() {
		if v := recover(); v != nil {
			h.logger.ErrorContext(ctx, "delivering a message from another replica panicked",
				slog.Any("panic", v), slog.String("stack", string(debug.Stack())))
		}
	}()

	result := envelope{Kind: kindResult, ID: message.ID}
	if conn := h.local(message.Key); conn == nil {
		result.Failure = failureNotConnected
	} else {
		reply, err := conn.call(ctx, message.Correlation, message.Data)
		switch {
		case err == nil:
			result.Data = reply
		case errors.Is(err, ErrNotConnected):
			result.Failure = failureNotConnected
		case errors.Is(err, ErrNoReply), errors.Is(err, context.Canceled):
			// The sender's own deadline has passed too: it is told all the
			// same, in case its clock runs behind. Canceled is this hub
			// stopping while the delivery waited.
			result.Failure = failureNoReply
		default:
			result.Failure = failureInternal
			h.logger.ErrorContext(ctx, "a message from another replica was not delivered",
				slog.String("key", message.Key), slog.Any("error", err))
		}
	}

	publishCtx, cancelPublish := context.WithTimeout(context.WithoutCancel(ctx), backplaneTimeout)
	defer cancelPublish()
	if err := h.publish(publishCtx, message.From, result); err != nil {
		h.logger.WarnContext(ctx, "the result of a delivery was not sent back", slog.Any("error", err))
	}
}

// closeFor closes the connection another replica asked this one to close.
// The message names the connection: one that arrives after the client came
// back to this replica must not close the connection it came back with.
func (h *Hub) closeFor(message envelope) {
	conn := h.local(message.Key)
	if conn == nil || conn.holder != message.Holder {
		return
	}

	cause := errClosedHere
	if websocket.StatusCode(message.Code) == StatusReplaced {
		cause = errReplaced
	}
	conn.close(websocket.StatusCode(message.Code), message.Reason, cause)
}

// running is the context of the work done for other replicas.
func (h *Hub) running() context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.run == nil {
		return context.Background()
	}
	return h.run
}

// Start listens to the other replicas and keeps this one's claims alive,
// until Stop is called or ctx is canceled. Without a backplane it only
// waits. It returns an error when the subscription cannot be made.
func (h *Hub) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan struct{})
	defer close(done)

	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return nil
	}
	h.cancel, h.done = cancel, done
	h.mu.Unlock()

	if h.backplane == nil {
		h.listen.Do(func() { close(h.listening) })
		<-ctx.Done()
		return nil
	}

	// Set before the subscription: its first message already needs it.
	h.mu.Lock()
	h.run = ctx
	h.mu.Unlock()

	stop, err := h.backplane.Subscribe(ctx, h.replica, h.receive)
	if err != nil {
		return fmt.Errorf("ws: listen to the other replicas: %w", err)
	}
	h.listen.Do(func() { close(h.listening) })

	h.renewClaims(ctx)

	// No more messages come in, then the ones being handled finish: their
	// context is canceled.
	stop()
	h.work.Wait()
	return nil
}

// Listening is closed once the hub hears the other replicas: from then on
// a message one of them sends for a connection of this one arrives. A hub
// with no backplane has nobody to hear, and it is closed when Start runs.
func (h *Hub) Listening() <-chan struct{} { return h.listening }

// Stop ends Start and waits for it, within ctx's deadline. Connections stay
// open: [Hub.Drain] closes them, and runs before.
func (h *Hub) Stop(ctx context.Context) error {
	h.mu.Lock()
	h.stopped = true
	cancel, done := h.cancel, h.done
	h.mu.Unlock()

	if cancel == nil {
		return nil
	}
	cancel()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("ws: stop the hub: %w", ctx.Err())
	}
}

// renewClaims extends the claim of every connection of this replica three
// times per lifetime, until ctx ends.
func (h *Hub) renewClaims(ctx context.Context) {
	ticker := time.NewTicker(h.claimTTL / 3)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		h.mu.Lock()
		conns := make([]*Conn, 0, len(h.conns))
		for _, conn := range h.conns {
			conns = append(conns, conn)
		}
		h.mu.Unlock()

		for _, conn := range conns {
			held, err := h.backplane.Renew(ctx, conn.key, conn.holder, h.claimTTL)
			if err != nil {
				if ctx.Err() == nil {
					// One line per round, not one per connection.
					h.logger.WarnContext(ctx, "websocket claims were not renewed", slog.Any("error", err))
				}
				break
			}

			current := h.local(conn.key) == conn
			switch {
			case held && !current:
				// It ended while this round ran, after it released its
				// claim: the renewal took the key again for nobody.
				h.release(ctx, conn)
			case !held && current:
				// Opened again on another replica, whose message did
				// not arrive.
				h.work.Go(func() { conn.close(StatusReplaced, reasonReplaced, errReplaced) })
			}
		}
	}
}

// drainGrace is how long Drain waits for the serving functions to return
// once it has cut the connections it could not close in time.
const drainGrace = time.Second

// Drain closes every connection of this replica with the status 1012
// (service restart), which tells the client to connect again, and waits for
// their serving functions to return. From then on Serve answers 503. It
// runs before the HTTP server stops, and before Stop.
//
// Give it a deadline. A client that is gone without having said so never
// answers the close, and the library waits five seconds for it: when ctx
// ends first, the connections still open are cut without the handshake.
// That is an ordinary end of a drain and not an error. Drain fails only
// when serving functions are still running a second after that.
func (h *Hub) Drain(ctx context.Context) error {
	h.mu.Lock()
	h.draining = true
	conns := make([]*Conn, 0, len(h.conns))
	for _, conn := range h.conns {
		conns = append(conns, conn)
	}
	h.mu.Unlock()

	var closing sync.WaitGroup
	for _, conn := range conns {
		closing.Go(func() { conn.close(websocket.StatusServiceRestart, reasonReconnect, errDrained) })
	}

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		closing.Wait()
		h.serving.Wait()
	}()

	select {
	case <-drained:
		return nil
	case <-ctx.Done():
	}

	cut := 0
	for _, conn := range conns {
		select {
		case <-conn.done:
		default:
			cut++
			conn.cut(errDrained)
		}
	}
	if cut > 0 {
		h.logger.WarnContext(ctx, "websockets cut without a closing handshake: the drain ran out of time", slog.Int("cut", cut))
	}

	// The goroutine above ends when the serving functions do.
	select {
	case <-drained:
		return nil
	case <-time.After(drainGrace):
		return fmt.Errorf("ws: drain: serving functions are still running %s after their connections were cut", drainGrace)
	}
}

// newID returns 128 random bits in hex.
func newID() string {
	var raw [16]byte
	// crypto/rand.Read never fails.
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
