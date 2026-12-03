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
// runs before the HTTP server stops:
//
//	lifecycle.New(lifecycle.WithServer(server, hub), lifecycle.WithOnStop(hub.Drain))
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

// WithOrigins lists the hosts whose pages may open a connection, besides
// the host the request is sent to, as patterns ("app.example.com",
// "*.example.com"). A browser sends the Origin header with every websocket
// and sends its cookies too, so a hub that trusts cookies must not accept
// every origin.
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
// are only answered, and a close is only seen, while a Read is waiting. Its
// context carries the values of the request's and none of its deadline; it
// is canceled once the connection is closed.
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
		hub:     h,
		sock:    sock,
		cancel:  cancel,
		done:    make(chan struct{}),
		waiting: make(map[string]chan []byte),
	}

	if !h.open(ctx, conn) {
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

// open makes conn the connection of its key, here and on the backplane, and
// closes the one it replaces. It reports false, with conn closed, when the
// connection cannot be kept.
func (h *Hub) open(ctx context.Context, conn *Conn) bool {
	h.mu.Lock()
	if h.draining {
		h.mu.Unlock()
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
	if h.backplane == nil {
		return true
	}

	claimCtx, cancel := context.WithTimeout(ctx, backplaneTimeout)
	defer cancel()

	holder, err := h.backplane.Claim(claimCtx, conn.key, h.replica, h.claimTTL)
	if err != nil {
		// A connection the other replicas cannot find would look open to
		// its client and closed to everyone else.
		h.logger.ErrorContext(ctx, "websocket closed: its key could not be claimed",
			slog.String("key", conn.key), slog.Any("error", err))
		h.drop(conn)
		conn.close(websocket.StatusTryAgainLater, reasonReconnect, err)
		return false
	}
	if holder != "" && holder != h.replica {
		if err := h.publish(claimCtx, holder, envelope{Kind: kindClose, Key: conn.key}); err != nil {
			// The other replica finds out at its next renewal.
			h.logger.WarnContext(ctx, "the replica that held the key was not told it lost it",
				slog.String("key", conn.key), slog.Any("error", err))
		}
	}
	return true
}

// drop takes conn out of the connections of this replica, if it is still
// the one of its key. It reports whether it was.
func (h *Hub) drop(conn *Conn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[conn.key] != conn {
		return false
	}
	delete(h.conns, conn.key)
	return true
}

// forget removes a connection that ended, here and on the backplane.
func (h *Hub) forget(ctx context.Context, conn *Conn) {
	if !h.drop(conn) || h.backplane == nil {
		// Replaced on this replica: the claim is the newer connection's.
		return
	}

	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), backplaneTimeout)
	defer cancel()
	if err := h.backplane.Release(releaseCtx, conn.key, h.replica); err != nil {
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
		return false, fmt.Errorf("ws: locate %s: %w", key, err)
	}
	return found, nil
}

// Send writes data, as a text message, to the connection open under key on
// whichever replica holds it. It returns once the message is written to the
// socket: [ErrNotConnected] when no connection is open under the key, and
// [ErrNoReply] when the replica that holds it did not confirm in time.
func (h *Hub) Send(ctx context.Context, key string, data []byte) error {
	_, err := h.request(ctx, key, "", data)
	return err
}

// Request writes data to the connection open under key and waits for the
// client's reply: the bytes the reading loop passes to [Conn.Resolve] with
// the same id. The id is whatever the application's protocol pairs a reply
// with its request by, and data carries it; two requests waiting on one
// connection need different ids.
//
// It fails with [ErrNotConnected] when no connection is open under the key
// or it closes while waiting, and with [ErrNoReply] when ctx ends first.
// Without a deadline in ctx it waits for the hub's request timeout.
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

	replica, found, err := h.backplane.Locate(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("ws: locate %s: %w", key, err)
	}
	// A claim of this replica with no connection behind it is one that is
	// closing, or was just opened and is not listed yet.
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
		return nil, err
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
		return nil, ErrNoReply.WithCause(context.Cause(ctx))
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
		h.work.Go(func() { h.replaced(message.Key) })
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
		case errors.Is(err, ErrNoReply):
			// The sender's own deadline has passed too: it is told all the
			// same, in case its clock runs behind.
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

// replaced closes the connection of key when another replica holds the key
// now.
func (h *Hub) replaced(key string) {
	conn := h.local(key)
	if conn == nil {
		return
	}

	ctx, cancel := context.WithTimeout(h.running(), backplaneTimeout)
	defer cancel()

	// The message may be older than the connection: the client can have
	// come back to this replica since.
	holder, found, err := h.backplane.Locate(ctx, key)
	if err != nil || !found || holder == h.replica {
		return
	}
	conn.close(StatusReplaced, reasonReplaced, errReplaced)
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
		<-ctx.Done()
		return nil
	}

	stop, err := h.backplane.Subscribe(ctx, h.replica, h.receive)
	if err != nil {
		return fmt.Errorf("ws: listen to the other replicas: %w", err)
	}
	h.mu.Lock()
	h.run = ctx
	h.mu.Unlock()
	h.listen.Do(func() { close(h.listening) })

	h.renewClaims(ctx)

	// No more messages come in, then the ones being handled finish: their
	// context is canceled.
	stop()
	h.work.Wait()
	return nil
}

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
			held, err := h.backplane.Renew(ctx, conn.key, h.replica, h.claimTTL)
			if err != nil {
				if ctx.Err() == nil {
					// One line per round, not one per connection.
					h.logger.WarnContext(ctx, "websocket claims were not renewed", slog.Any("error", err))
				}
				break
			}
			if !held && h.local(conn.key) == conn {
				// Opened again on another replica, whose message did
				// not arrive.
				h.work.Go(func() { conn.close(StatusReplaced, reasonReplaced, errReplaced) })
			}
		}
	}
}

// Drain closes every connection of this replica with the status 1012
// (service restart), which tells the client to connect again, and waits for
// their serving functions to return, within ctx's deadline. From then on
// Serve answers 503. It runs before the HTTP server stops, and before Stop.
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
		// Out of time for the closing handshake: cut what is left. The
		// waiting goroutine ends once the serving functions see it.
		for _, conn := range conns {
			_ = conn.sock.CloseNow()
		}
		return fmt.Errorf("ws: drain %d connections: %w", len(conns), ctx.Err())
	}
}

// newID returns 128 random bits in hex.
func newID() string {
	var raw [16]byte
	// crypto/rand.Read never fails.
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
