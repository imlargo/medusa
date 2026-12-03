package ws

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/imlargo/medusa/ws/wstest"
)

var quiet = slog.New(slog.DiscardHandler)

const patience = 5 * time.Second

// serve returns a server that opens every request as a connection of hub,
// under the key in its query. Its reading loop takes "id:reply" as the reply
// to the request with that id, and sends anything else to received.
func serve(t *testing.T, hub *Hub, received chan<- string) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.Serve(w, r, r.URL.Query().Get("key"), func(ctx context.Context, conn *Conn) error {
			for {
				_, data, err := conn.Read(ctx)
				if err != nil {
					return err
				}
				if id, reply, isReply := strings.Cut(string(data), ":"); isReply {
					conn.Resolve(id, []byte(reply))
				} else if received != nil {
					received <- string(data)
				}
			}
		})
	}))
	t.Cleanup(server.Close)
	return server
}

// start runs hub until the test ends, and returns once it listens.
func start(t *testing.T, hub *Hub) {
	t.Helper()

	failed := make(chan error, 1)
	go func() { failed <- hub.Start(context.Background()) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		defer cancel()
		if err := hub.Stop(ctx); err != nil {
			t.Errorf("stop the hub: %v", err)
		}
		if err := <-failed; err != nil {
			t.Errorf("the hub failed: %v", err)
		}
	})

	select {
	case <-hub.Listening():
	case <-time.After(patience):
		t.Fatal("the hub never listened")
	}
}

// dial opens a connection under key and waits until hub holds it.
func dial(t *testing.T, server *httptest.Server, hub *Hub, key string) *websocket.Conn {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()

	client, resp, err := websocket.Dial(ctx, socketURL(server, key), nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial %s: %v", key, err)
	}
	t.Cleanup(func() { _ = client.CloseNow() })

	eventually(t, "the hub holds "+key, func() bool {
		conn := hub.local(key)
		return conn != nil
	})
	return client
}

func socketURL(server *httptest.Server, key string) string {
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/?key=" + key
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()

	deadline := time.Now().Add(patience)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting until %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// read returns the next text message client receives.
func read(t *testing.T, client *websocket.Conn) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	_, data, err := client.Read(ctx)
	if err != nil {
		t.Fatalf("read from the socket: %v", err)
	}
	return string(data)
}

// closedWith reads until the connection is closed and returns the status it
// was closed with.
func closedWith(t *testing.T, client *websocket.Conn) websocket.StatusCode {
	t.Helper()

	status, err := closeStatusOf(client)
	if err != nil {
		t.Fatalf("the socket ended without a close: %v", err)
	}
	return status
}

// closeStatusOf is closedWith for a goroutine that is not the test's.
func closeStatusOf(client *websocket.Conn) (websocket.StatusCode, error) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	for {
		if _, _, err := client.Read(ctx); err != nil {
			if status := websocket.CloseStatus(err); status != -1 {
				return status, nil
			}
			return 0, err
		}
	}
}

// answer makes client reply "pong" to the next request it receives, which
// carries its id before a space.
func answer(t *testing.T, client *websocket.Conn) {
	t.Helper()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		defer cancel()
		_, data, err := client.Read(ctx)
		if err != nil {
			return
		}
		id, _, _ := strings.Cut(string(data), " ")
		_ = client.Write(ctx, websocket.MessageText, []byte(id+":pong"))
	}()
}

func TestSendWritesToTheConnectionOfTheKey(t *testing.T) {
	hub := NewHub(quiet)
	server := serve(t, hub, nil)
	client := dial(t, server, hub, "ada")

	if err := hub.Send(t.Context(), "ada", []byte("hello")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := read(t, client); got != "hello" {
		t.Errorf("the client read %q, want hello", got)
	}

	if err := hub.Send(t.Context(), "nobody", []byte("hello")); !errors.Is(err, ErrNotConnected) {
		t.Errorf("Send to a key with no connection = %v, want ErrNotConnected", err)
	}
	if connected, err := hub.Connected(t.Context(), "ada"); err != nil || !connected {
		t.Errorf("Connected(ada) = %v, %v, want true", connected, err)
	}
	if connected, err := hub.Connected(t.Context(), "nobody"); err != nil || connected {
		t.Errorf("Connected(nobody) = %v, %v, want false", connected, err)
	}
}

func TestTheServingFunctionReadsWhatTheClientSends(t *testing.T) {
	hub := NewHub(quiet)
	received := make(chan string, 1)
	server := serve(t, hub, received)
	client := dial(t, server, hub, "ada")

	if err := client.Write(t.Context(), websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if got != "hi" {
			t.Errorf("the server read %q, want hi", got)
		}
	case <-time.After(patience):
		t.Fatal("the server read nothing")
	}
}

func TestRequestReturnsTheClientsReply(t *testing.T) {
	hub := NewHub(quiet)
	server := serve(t, hub, nil)
	client := dial(t, server, hub, "ada")
	answer(t, client)

	reply, err := hub.Request(t.Context(), "ada", "7", []byte("7 ping"))
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if string(reply) != "pong" {
		t.Errorf("reply = %q, want pong", reply)
	}

	if _, err := hub.Request(t.Context(), "ada", "", []byte("ping")); err == nil {
		t.Error("a Request without an id succeeded")
	}
}

func TestARequestNobodyAnswersGivesUpAndLeavesTheConnectionOpen(t *testing.T) {
	hub := NewHub(quiet)
	server := serve(t, hub, nil)
	client := dial(t, server, hub, "ada")

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := hub.Request(ctx, "ada", "7", []byte("7 ping")); !errors.Is(err, ErrNoReply) {
		t.Fatalf("Request = %v, want ErrNoReply", err)
	}
	if got := read(t, client); got != "7 ping" {
		t.Errorf("the client read %q, want the request", got)
	}

	// A reply that comes after the request gave up is not anyone's.
	if hub.local("ada").Resolve("7", []byte("late")) {
		t.Error("Resolve found a request that had given up")
	}
	if err := hub.Send(t.Context(), "ada", []byte("still here")); err != nil {
		t.Fatalf("Send after a request that gave up: %v", err)
	}
	if got := read(t, client); got != "still here" {
		t.Errorf("the client read %q, want still here", got)
	}
}

func TestARequestFailsWhenItsConnectionCloses(t *testing.T) {
	hub := NewHub(quiet)
	server := serve(t, hub, nil)
	client := dial(t, server, hub, "ada")

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		defer cancel()
		if _, _, err := client.Read(ctx); err == nil {
			_ = client.Close(websocket.StatusNormalClosure, "")
		}
	}()

	if _, err := hub.Request(t.Context(), "ada", "7", []byte("7 ping")); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("Request = %v, want ErrNotConnected", err)
	}
	eventually(t, "the hub forgets the connection", func() bool { return hub.Len() == 0 })
}

func TestAnotherReplicaReachesTheConnection(t *testing.T) {
	plane := wstest.NewBackplane()
	holder := NewHub(quiet, WithBackplane(plane))
	other := NewHub(quiet, WithBackplane(plane))
	start(t, holder)
	start(t, other)

	server := serve(t, holder, nil)
	client := dial(t, server, holder, "ada")

	if err := other.Send(t.Context(), "ada", []byte("hello")); err != nil {
		t.Fatalf("Send from the other replica: %v", err)
	}
	if got := read(t, client); got != "hello" {
		t.Errorf("the client read %q, want hello", got)
	}

	answer(t, client)
	reply, err := other.Request(t.Context(), "ada", "7", []byte("7 ping"))
	if err != nil {
		t.Fatalf("Request from the other replica: %v", err)
	}
	if string(reply) != "pong" {
		t.Errorf("reply = %q, want pong", reply)
	}

	if connected, err := other.Connected(t.Context(), "ada"); err != nil || !connected {
		t.Errorf("Connected on the other replica = %v, %v, want true", connected, err)
	}
	if err := other.Send(t.Context(), "nobody", []byte("hello")); !errors.Is(err, ErrNotConnected) {
		t.Errorf("Send to a key with no connection = %v, want ErrNotConnected", err)
	}
	if holder.Len() != 1 || other.Len() != 0 {
		t.Errorf("connections: holder %d, other %d, want 1 and 0", holder.Len(), other.Len())
	}
}

func TestAnotherReplicaHearsThatNobodyAnswered(t *testing.T) {
	plane := wstest.NewBackplane()
	holder := NewHub(quiet, WithBackplane(plane))
	other := NewHub(quiet, WithBackplane(plane))
	start(t, holder)
	start(t, other)

	server := serve(t, holder, nil)
	dial(t, server, holder, "ada")

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := other.Request(ctx, "ada", "7", []byte("7 ping")); !errors.Is(err, ErrNoReply) {
		t.Fatalf("Request = %v, want ErrNoReply", err)
	}

	// A claim left by a replica that is gone: nobody answers for it.
	if _, err := plane.Claim(t.Context(), "ghost", "a replica that died", time.Minute); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := other.Send(ctx, "ghost", []byte("hello")); !errors.Is(err, ErrNoReply) {
		t.Fatalf("Send to a replica that died = %v, want ErrNoReply", err)
	}
}

func TestAHubThatIsNotStartedDoesNotForward(t *testing.T) {
	plane := wstest.NewBackplane()
	if _, err := plane.Claim(t.Context(), "ada", "another replica", time.Minute); err != nil {
		t.Fatal(err)
	}

	hub := NewHub(quiet, WithBackplane(plane))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	err := hub.Send(ctx, "ada", []byte("hello"))
	if err == nil || errors.Is(err, ErrNotConnected) || errors.Is(err, ErrNoReply) {
		t.Fatalf("Send from a hub that is not started = %v, want an error that says so", err)
	}
}

func TestANewConnectionReplacesTheOneOfItsKey(t *testing.T) {
	t.Run("on the same replica", func(t *testing.T) {
		hub := NewHub(quiet)
		server := serve(t, hub, nil)

		first := dial(t, server, hub, "ada")
		held := hub.local("ada")
		second := dial(t, server, hub, "ada")
		eventually(t, "the hub holds the second connection", func() bool { return hub.local("ada") != held })

		if status := closedWith(t, first); status != StatusReplaced {
			t.Errorf("the first connection was closed with %d, want %d", status, StatusReplaced)
		}
		if err := hub.Send(t.Context(), "ada", []byte("hello")); err != nil {
			t.Fatalf("Send: %v", err)
		}
		if got := read(t, second); got != "hello" {
			t.Errorf("the second connection read %q, want hello", got)
		}
		if hub.Len() != 1 {
			t.Errorf("connections = %d, want 1", hub.Len())
		}
	})

	t.Run("on another replica", func(t *testing.T) {
		plane := wstest.NewBackplane()
		one := NewHub(quiet, WithBackplane(plane))
		two := NewHub(quiet, WithBackplane(plane))
		start(t, one)
		start(t, two)

		first := dial(t, serve(t, one, nil), one, "ada")
		second := dial(t, serve(t, two, nil), two, "ada")

		if status := closedWith(t, first); status != StatusReplaced {
			t.Errorf("the first connection was closed with %d, want %d", status, StatusReplaced)
		}
		eventually(t, "the first replica forgets the connection", func() bool { return one.Len() == 0 })

		// The first one ending must not take the claim of the second.
		if holder, found, _ := plane.Locate(t.Context(), "ada"); !found || replicaOf(holder) != two.replica {
			t.Fatalf("the key is held by %q (found %v), want the second replica", holder, found)
		}
		if err := one.Send(t.Context(), "ada", []byte("hello")); err != nil {
			t.Fatalf("Send from the first replica: %v", err)
		}
		if got := read(t, second); got != "hello" {
			t.Errorf("the second connection read %q, want hello", got)
		}
	})
}

func TestAConnectionThatEndsIsForgotten(t *testing.T) {
	plane := wstest.NewBackplane()
	hub := NewHub(quiet, WithBackplane(plane))
	start(t, hub)
	client := dial(t, serve(t, hub, nil), hub, "ada")

	if err := client.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("close: %v", err)
	}
	eventually(t, "the hub forgets the connection", func() bool { return hub.Len() == 0 })
	eventually(t, "the claim is released", func() bool {
		_, found, _ := plane.Locate(context.Background(), "ada")
		return !found
	})
	if err := hub.Send(t.Context(), "ada", []byte("hello")); !errors.Is(err, ErrNotConnected) {
		t.Errorf("Send = %v, want ErrNotConnected", err)
	}
}

func TestTheApplicationClosesAConnection(t *testing.T) {
	hub := NewHub(quiet)
	client := dial(t, serve(t, hub, nil), hub, "ada")

	go hub.local("ada").Close(websocket.StatusPolicyViolation, "not allowed")
	if status := closedWith(t, client); status != websocket.StatusPolicyViolation {
		t.Errorf("closed with %d, want %d", status, websocket.StatusPolicyViolation)
	}
	eventually(t, "the hub forgets the connection", func() bool { return hub.Len() == 0 })
}

func TestClaimsAreRenewed(t *testing.T) {
	plane := wstest.NewBackplane()
	hub := NewHub(quiet, WithBackplane(plane))
	hub.claimTTL = 30 * time.Millisecond
	start(t, hub)
	client := dial(t, serve(t, hub, nil), hub, "ada")

	// A claim that ran out, after the backplane was away for a while.
	plane.Expire("ada")
	eventually(t, "the claim is taken again", func() bool {
		holder, found, _ := plane.Locate(context.Background(), "ada")
		return found && replicaOf(holder) == hub.replica
	})

	// A replica that took the key and whose message never arrived.
	if _, err := plane.Claim(t.Context(), "ada", "another replica", time.Minute); err != nil {
		t.Fatal(err)
	}
	if status := closedWith(t, client); status != StatusReplaced {
		t.Errorf("closed with %d, want %d", status, StatusReplaced)
	}
	eventually(t, "the hub forgets the connection", func() bool { return hub.Len() == 0 })
	if holder, _, _ := plane.Locate(t.Context(), "ada"); holder != "another replica" {
		t.Errorf("the key is held by %q, want the replica that took it", holder)
	}
}

func TestDrainClosesEveryConnectionAndRefusesNewOnes(t *testing.T) {
	plane := wstest.NewBackplane()
	hub := NewHub(quiet, WithBackplane(plane))
	start(t, hub)
	server := serve(t, hub, nil)
	ada := dial(t, server, hub, "ada")
	grace := dial(t, server, hub, "grace")

	type closed struct {
		status websocket.StatusCode
		err    error
	}
	closes := make(chan closed, 2)
	for _, client := range []*websocket.Conn{ada, grace} {
		go func() {
			status, err := closeStatusOf(client)
			closes <- closed{status, err}
		}()
	}

	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := hub.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	for range 2 {
		if got := <-closes; got.err != nil || got.status != websocket.StatusServiceRestart {
			t.Errorf("closed with %d (%v), want %d", got.status, got.err, websocket.StatusServiceRestart)
		}
	}
	if hub.Len() != 0 {
		t.Errorf("connections after the drain = %d, want 0", hub.Len())
	}
	if _, found, _ := plane.Locate(t.Context(), "ada"); found {
		t.Error("the claim of a drained connection is still there")
	}

	_, resp, err := websocket.Dial(ctx, socketURL(server, "ada"), nil)
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err == nil {
		t.Fatal("a draining hub opened a connection")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a draining hub answered %v, want 503", resp)
	}
}

func TestTheDeadlineOfTheRequestDoesNotEndTheConnection(t *testing.T) {
	hub := NewHub(quiet)
	received := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// What a timeout middleware does to every request.
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Millisecond)
		defer cancel()
		hub.Serve(w, r.WithContext(ctx), "ada", func(ctx context.Context, conn *Conn) error {
			for {
				if _, _, err := conn.Read(ctx); err != nil {
					return err
				}
				close(received)
			}
		})
	}))
	t.Cleanup(server.Close)
	client := dial(t, server, hub, "ada")

	time.Sleep(60 * time.Millisecond)
	if err := client.Write(t.Context(), websocket.MessageText, []byte("still here")); err != nil {
		t.Fatalf("write after the request's deadline: %v", err)
	}
	select {
	case <-received:
	case <-time.After(patience):
		t.Fatal("the server read nothing after the request's deadline")
	}
}

func TestAClientThatStopsAnsweringPingsIsDropped(t *testing.T) {
	hub := NewHub(quiet, WithPingInterval(200*time.Millisecond))
	server := serve(t, hub, nil)

	// This client never reads, so it never answers a ping.
	dial(t, server, hub, "silent")
	eventually(t, "the silent connection is dropped", func() bool { return hub.Len() == 0 })

	// One that reads stays.
	reading := dial(t, server, hub, "reading")
	go func() {
		for {
			if _, _, err := reading.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	time.Sleep(500 * time.Millisecond)
	if hub.Len() != 1 {
		t.Fatalf("connections = %d, want the one that answers pings", hub.Len())
	}
}

func TestAnOriginThatIsNotAllowedIsRefused(t *testing.T) {
	// A host, and an origin as a browser sends it, scheme included.
	hub := NewHub(quiet, WithOrigins("app.example.com", "https://admin.example.com"))
	server := serve(t, hub, nil)

	for origin, want := range map[string]bool{
		"https://app.example.com":   true,
		"http://app.example.com":    true,
		"https://admin.example.com": true,
		"http://admin.example.com":  false,
		"https://evil.example.net":  false,
	} {
		ctx, cancel := context.WithTimeout(t.Context(), patience)
		client, resp, err := websocket.Dial(ctx, socketURL(server, "ada"), &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": []string{origin}},
		})
		cancel()
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if client != nil {
			_ = client.CloseNow()
		}
		if opened := err == nil; opened != want {
			t.Errorf("a connection from %s: opened %v, want %v (%v)", origin, opened, want, err)
		}
	}
}

func TestADrainCutsAConnectionThatDoesNotAnswerTheClose(t *testing.T) {
	plane := wstest.NewBackplane()
	hub := NewHub(quiet, WithBackplane(plane))
	start(t, hub)

	// This client never reads, so it never answers the close: the closing
	// handshake alone would wait five seconds for it.
	dial(t, serve(t, hub, nil), hub, "silent")

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	began := time.Now()
	if err := hub.Drain(ctx); err != nil {
		t.Fatalf("Drain with a connection it had to cut: %v", err)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("Drain took %s, want its deadline and little more", took)
	}
	if hub.Len() != 0 {
		t.Errorf("connections after the drain = %d, want 0", hub.Len())
	}
	if _, found, _ := plane.Locate(t.Context(), "silent"); found {
		t.Error("the claim of a connection that was cut is still there")
	}
}

func TestAConnectionThatCannotBeClaimedLeavesTheOneBefore(t *testing.T) {
	plane := wstest.NewBackplane()
	hub := NewHub(quiet, WithBackplane(plane))
	start(t, hub)
	server := serve(t, hub, nil)
	first := dial(t, server, hub, "ada")
	held := hub.local("ada")

	plane.FailWith(errors.New("the backplane is away"))

	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	second, resp, err := websocket.Dial(ctx, socketURL(server, "ada"), nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = second.CloseNow() })
	if status := closedWith(t, second); status != websocket.StatusTryAgainLater {
		t.Errorf("the connection that could not be claimed was closed with %d, want %d", status, websocket.StatusTryAgainLater)
	}

	// The first one is still the connection of the key, and still works.
	if hub.local("ada") != held {
		t.Fatal("the connection that could not be claimed replaced the one before")
	}
	if err := hub.Send(t.Context(), "ada", []byte("hello")); err != nil {
		t.Fatalf("Send to the first connection: %v", err)
	}
	if got := read(t, first); got != "hello" {
		t.Errorf("the first connection read %q, want hello", got)
	}

	// What needs the backplane says that it is away, and not that the
	// other end is gone.
	if err := hub.Send(t.Context(), "grace", []byte("hello")); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Send to another replica with the backplane away = %v, want ErrUnavailable", err)
	}
	if _, err := hub.Connected(t.Context(), "grace"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Connected with the backplane away = %v, want ErrUnavailable", err)
	}
}

func TestACloseForAConnectionThatIsGoneClosesNothing(t *testing.T) {
	plane := wstest.NewBackplane()
	hub := NewHub(quiet, WithBackplane(plane))
	start(t, hub)
	client := dial(t, serve(t, hub, nil), hub, "ada")

	// A message for the connection the key had before this one, which
	// arrives after the client came back.
	hub.closeFor(envelope{Kind: kindClose, Key: "ada", Holder: hub.replica + holderSeparator + "an older connection", Code: int(StatusReplaced), Reason: reasonReplaced})

	if err := hub.Send(t.Context(), "ada", []byte("hello")); err != nil {
		t.Fatalf("Send after a close that was for another connection: %v", err)
	}
	if got := read(t, client); got != "hello" {
		t.Errorf("the client read %q, want hello", got)
	}
}

func TestAReleaseOfAnOlderConnectionKeepsTheClaimOfTheNewer(t *testing.T) {
	plane := wstest.NewBackplane()
	hub := NewHub(quiet, WithBackplane(plane))
	start(t, hub)
	server := serve(t, hub, nil)

	first := dial(t, server, hub, "ada")
	older := hub.local("ada")
	dial(t, server, hub, "ada")
	eventually(t, "the hub holds the second connection", func() bool { return hub.local("ada") != older })
	newer := hub.local("ada")

	closedWith(t, first)
	// The older connection has ended and released what it could.
	select {
	case <-older.done:
	case <-time.After(patience):
		t.Fatal("the older connection never ended")
	}
	if holder, found, _ := plane.Locate(t.Context(), "ada"); !found || holder != newer.holder {
		t.Fatalf("the key is held by %q (found %v), want the newer connection %q", holder, found, newer.holder)
	}
}

func TestDisconnectClosesTheConnectionOfAKey(t *testing.T) {
	plane := wstest.NewBackplane()
	holder := NewHub(quiet, WithBackplane(plane))
	other := NewHub(quiet, WithBackplane(plane))
	start(t, holder)
	start(t, other)
	server := serve(t, holder, nil)

	for name, hub := range map[string]*Hub{"the replica that holds it": holder, "another replica": other} {
		client := dial(t, server, holder, "ada")

		closed := make(chan websocket.StatusCode, 1)
		go func() {
			status, _ := closeStatusOf(client)
			closed <- status
		}()

		if err := hub.Disconnect(t.Context(), "ada", websocket.StatusPolicyViolation, "signed out"); err != nil {
			t.Fatalf("Disconnect from %s: %v", name, err)
		}
		select {
		case status := <-closed:
			if status != websocket.StatusPolicyViolation {
				t.Errorf("Disconnect from %s closed with %d, want %d", name, status, websocket.StatusPolicyViolation)
			}
		case <-time.After(patience):
			t.Fatalf("Disconnect from %s closed nothing", name)
		}
		eventually(t, "the hub forgets the connection", func() bool { return holder.Len() == 0 })
	}

	if err := other.Disconnect(t.Context(), "nobody", websocket.StatusNormalClosure, ""); err != nil {
		t.Errorf("Disconnect of a key with no connection: %v", err)
	}
}

func TestTwoRequestsCannotWaitUnderOneID(t *testing.T) {
	hub := NewHub(quiet)
	dial(t, serve(t, hub, nil), hub, "ada")

	first := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := hub.Request(ctx, "ada", "7", []byte("7 ping"))
		first <- err
	}()
	eventually(t, "the first request waits", func() bool {
		conn := hub.local("ada")
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return len(conn.waiting) == 1
	})

	if _, err := hub.Request(t.Context(), "ada", "7", []byte("7 ping")); !errors.Is(err, ErrIDInUse) {
		t.Errorf("a second Request under the same id = %v, want ErrIDInUse", err)
	}
	if err := <-first; !errors.Is(err, ErrNoReply) {
		t.Errorf("the first Request = %v, want ErrNoReply", err)
	}
}

func TestACallerThatGoesAwayIsNotAConnectionThatDidNotAnswer(t *testing.T) {
	hub := NewHub(quiet)
	client := dial(t, serve(t, hub, nil), hub, "ada")

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		// Once the request is on the socket, its caller leaves.
		_, _, _ = client.Read(context.Background())
		cancel()
	}()
	_, err := hub.Request(ctx, "ada", "7", []byte("7 ping"))
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrNoReply) {
		t.Fatalf("Request whose caller went away = %v, want context.Canceled", err)
	}

	if err := hub.Send(t.Context(), "ada", []byte("still here")); err != nil {
		t.Fatalf("Send after a caller went away: %v", err)
	}
	if got := read(t, client); got != "still here" {
		t.Errorf("the client read %q, want still here", got)
	}
}

func TestAMessageOverTheReadLimitClosesTheConnection(t *testing.T) {
	hub := NewHub(quiet, WithReadLimit(16))
	client := dial(t, serve(t, hub, nil), hub, "ada")

	if err := client.Write(t.Context(), websocket.MessageText, []byte(strings.Repeat("x", 64))); err != nil {
		t.Fatalf("write: %v", err)
	}
	if status := closedWith(t, client); status != websocket.StatusMessageTooBig {
		t.Errorf("closed with %d, want %d", status, websocket.StatusMessageTooBig)
	}
	eventually(t, "the hub forgets the connection", func() bool { return hub.Len() == 0 })
}

func TestAServingFunctionThatPanicsLeavesNothingBehind(t *testing.T) {
	plane := wstest.NewBackplane()
	hub := NewHub(quiet, WithBackplane(plane))
	start(t, hub)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = recover() }()
		hub.Serve(w, r, "ada", func(ctx context.Context, conn *Conn) error {
			if _, _, err := conn.Read(ctx); err != nil {
				return err
			}
			panic("a bug in the application")
		})
	}))
	t.Cleanup(server.Close)
	client := dial(t, server, hub, "ada")

	if err := client.Write(t.Context(), websocket.MessageText, []byte("boom")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if status := closedWith(t, client); status != websocket.StatusInternalError {
		t.Errorf("closed with %d, want %d", status, websocket.StatusInternalError)
	}
	eventually(t, "the hub forgets the connection", func() bool { return hub.Len() == 0 })
	if _, found, _ := plane.Locate(t.Context(), "ada"); found {
		t.Error("the claim of a connection whose serving function panicked is still there")
	}
}
