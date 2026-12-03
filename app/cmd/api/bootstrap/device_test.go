package bootstrap

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/postgres/backplane"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/redis"
	"github.com/imlargo/medusa/redis/redistest"
	"github.com/imlargo/medusa/ws"

	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/device"
)

// call sends a JSON request as the client's user and returns the status and
// the body.
func (s *streamClient) call(method, path, body string, header http.Header) (int, map[string]any) {
	s.t.Helper()

	req, err := http.NewRequestWithContext(s.ctx, method, s.base+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatalf("build %s %s: %v", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+s.access)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, values := range header {
		req.Header[name] = values
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	answer := map[string]any{}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		s.t.Fatalf("%s %s: the body is not JSON: %v", method, path, err)
	}
	return resp.StatusCode, answer
}

// socketURL is the URL of the device's socket, with a new ticket.
func (s *streamClient) socketURL() string {
	s.t.Helper()

	status, body := s.call(http.MethodPost, "/v1/device/ticket", "", nil)
	ticket, _ := body["ticket"].(string)
	if status != http.StatusCreated || ticket == "" || body["expires_at"] == nil {
		s.t.Fatalf("a ticket = %d %v, want 201 with the ticket and when it expires", status, body)
	}
	return "ws" + strings.TrimPrefix(s.base, "http") + "/v1/device/socket?" + url.Values{auth.TicketParam: {ticket}}.Encode()
}

// dial opens a socket and returns it, or the status it was refused with.
func (s *streamClient) dial(socketURL string) (*websocket.Conn, int) {
	s.t.Helper()

	socket, resp, err := websocket.Dial(s.ctx, socketURL, nil)
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		if resp == nil {
			s.t.Fatalf("dial the socket: %v", err)
		}
		return nil, resp.StatusCode
	}
	s.t.Cleanup(func() { _ = socket.CloseNow() })
	return socket, resp.StatusCode
}

// connectDevice opens the user's device socket and waits until hub holds it.
func (s *streamClient) connectDevice(hub *ws.Hub) *websocket.Conn {
	s.t.Helper()

	socket, status := s.dial(s.socketURL())
	if socket == nil {
		s.t.Fatalf("the socket with a ticket was refused with %d", status)
	}

	deadline := time.Now().Add(5 * time.Second)
	for hub.Len() == 0 {
		if time.Now().After(deadline) {
			s.t.Fatal("the hub never held the socket")
		}
		time.Sleep(2 * time.Millisecond)
	}
	return socket
}

// echo answers every command the device receives with its name, until the
// socket closes.
func echo(socket *websocket.Conn) {
	go func() {
		for {
			_, data, err := socket.Read(context.Background())
			if err != nil {
				return
			}
			var command struct {
				ID      string `json:"id"`
				Command string `json:"command"`
			}
			if err := json.Unmarshal(data, &command); err != nil {
				return
			}
			answer, _ := json.Marshal(map[string]any{"id": command.ID, "result": map[string]any{"did": command.Command}})
			if err := socket.Write(context.Background(), websocket.MessageText, answer); err != nil {
				return
			}
		}
	}()
}

func TestACommandReachesTheDeviceAndItsReplyComesBack(t *testing.T) {
	c := newTestContainer(t, nil)
	client := newStreamClient(t, c)

	if status, body := client.call(http.MethodGet, "/v1/device", "", nil); status != http.StatusOK || body["connected"] != false {
		t.Fatalf("the device before it connects = %d %v, want 200 and not connected", status, body)
	}
	status, body := client.call(http.MethodPost, "/v1/device/commands", `{"command":"ping"}`, nil)
	if status != http.StatusUnprocessableEntity || body["code"] != ws.ErrNotConnected.Code() {
		t.Fatalf("a command for a device that is not connected = %d %v, want 422 %s", status, body, ws.ErrNotConnected.Code())
	}

	echo(client.connectDevice(c.Sockets))

	if status, body := client.call(http.MethodGet, "/v1/device", "", nil); status != http.StatusOK || body["connected"] != true {
		t.Fatalf("the device once connected = %d %v, want 200 and connected", status, body)
	}
	status, body = client.call(http.MethodPost, "/v1/device/commands", `{"command":"ping","args":{"times":2}}`, nil)
	result, _ := body["result"].(map[string]any)
	if status != http.StatusOK || result["did"] != "ping" {
		t.Fatalf("a command for a connected device = %d %v, want 200 and the device's reply", status, body)
	}
}

func TestTheDeviceSocketOpensWithATicketOnce(t *testing.T) {
	c := newTestContainer(t, nil)
	client := newStreamClient(t, c)
	base := "ws" + strings.TrimPrefix(client.base, "http") + "/v1/device/socket"

	socketURL := client.socketURL()
	if socket, status := client.dial(socketURL); socket == nil {
		t.Fatalf("the socket with a ticket was refused with %d", status)
	}

	// A ticket for the event stream is for another kind of connection.
	streamTicket, _, _ := strings.Cut(strings.TrimPrefix(client.ticket(), "/v1/events?ticket="), "&")

	refused := map[string]string{
		"a used ticket":            socketURL,
		"no ticket":                base,
		"a ticket nobody issued":   base + "?ticket=AAAAAAAAAAAAAAAAAAAAAAAAAA",
		"the access token":         base + "?ticket=" + client.access,
		"a ticket of the stream":   base + "?ticket=" + streamTicket,
		"the access token by name": base + "?access_token=" + client.access,
	}
	for name, target := range refused {
		if socket, status := client.dial(target); socket != nil || status != http.StatusUnauthorized {
			t.Errorf("the socket with %s: opened %v, status %d; want it refused with 401", name, socket != nil, status)
		}
	}

	// Without a ticket the answer is the problem document of any route.
	status, body := client.call(http.MethodGet, "/v1/device/socket", "", nil)
	if status != http.StatusUnauthorized || body["code"] != medusa.ErrMissingCredentials.Code() {
		t.Errorf("the socket without a ticket = %d %v, want 401 %s", status, body, medusa.ErrMissingCredentials.Code())
	}

	header := http.Header{"Idempotency-Key": {"8b9c7a52-7c1d-4a55-9d0e-1f3e2a4b5c6d"}}
	status, body = client.call(http.MethodPost, "/v1/device/ticket", "", header)
	if status != http.StatusBadRequest || body["code"] != device.ErrTicketWithIdempotencyKey.Code() || body["ticket"] != nil {
		t.Errorf("a ticket with an Idempotency-Key = %d %v, want 400 %s and no ticket", status, body, device.ErrTicketWithIdempotencyKey.Code())
	}
}

// A socket bought with a ticket has no token whose expiry could end it. It
// ends after one lifetime of an access token, so it does not outlive a
// sign-out for longer than a token does.
func TestTheDeviceSocketEndsAfterTheLifetimeOfAnAccessToken(t *testing.T) {
	c := newTestContainer(t, func(c *Container) {
		c.Handlers.Device = device.NewHandler(c.Sockets, c.socketTickets(), 500*time.Millisecond)
	})
	client := newStreamClient(t, c)
	socket := client.connectDevice(c.Sockets)

	for {
		_, _, err := socket.Read(client.ctx)
		if err == nil {
			continue
		}
		if status := websocket.CloseStatus(err); status != device.StatusExpired {
			t.Fatalf("the socket ended with %d (%v), want %d", status, err, device.StatusExpired)
		}
		return
	}
}

func TestAShutdownClosesTheDeviceSocketWithAReasonToReconnect(t *testing.T) {
	c := newTestContainer(t, func(c *Container) { c.Config.Runtime.ShutdownTimeout = 9 * time.Second })
	client := newStreamClient(t, c)
	socket := client.connectDevice(c.Sockets)

	closed := make(chan websocket.StatusCode, 1)
	go func() {
		for {
			if _, _, err := socket.Read(context.Background()); err != nil {
				closed <- websocket.CloseStatus(err)
				return
			}
		}
	}()

	if err := c.DrainConnections(client.ctx); err != nil {
		t.Fatalf("DrainConnections: %v", err)
	}
	select {
	case status := <-closed:
		if status != websocket.StatusServiceRestart {
			t.Errorf("the socket was closed with %d, want %d", status, websocket.StatusServiceRestart)
		}
	case <-client.ctx.Done():
		t.Fatal("the socket was not closed")
	}

	// From then on the replica opens no socket: the device goes to another.
	if again, status := client.dial(client.socketURL()); again != nil || status != http.StatusServiceUnavailable {
		t.Errorf("a socket on a replica that is shutting down: opened %v, status %d; want 503", again != nil, status)
	}
}

// twoReplicas builds two containers whose hubs share plane and nothing
// else, and starts both hubs.
func twoReplicas(t *testing.T, plane func() ws.Backplane) (holder, other *Container) {
	t.Helper()
	replica := func() *Container {
		c := newTestContainer(t, func(c *Container) {
			c.Sockets = ws.NewHub(c.Logger, ws.WithBackplane(plane()))
			c.Handlers.Device = device.NewHandler(c.Sockets, c.socketTickets(), time.Minute)
		})

		failed := make(chan error, 1)
		go func() { failed <- c.Sockets.Start(context.Background()) }()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := c.Sockets.Stop(ctx); err != nil {
				t.Errorf("stop the hub: %v", err)
			}
			if err := <-failed; err != nil {
				t.Errorf("the hub failed: %v", err)
			}
		})

		select {
		case <-c.Sockets.Listening():
		case <-time.After(5 * time.Second):
			t.Fatal("the hub never listened")
		}
		return c
	}
	return replica(), replica()
}

// commandReachesTheOtherReplica opens a device's socket on holder and sends
// it a command through other.
func commandReachesTheOtherReplica(t *testing.T, holder, other *Container) {
	t.Helper()
	phone := newStreamClient(t, holder)
	echo(phone.connectDevice(holder.Sockets))

	// The same user, asking the replica that does not hold the socket.
	caller := newStreamClient(t, other)
	if status, body := caller.call(http.MethodGet, "/v1/device", "", nil); status != http.StatusOK || body["connected"] != true {
		t.Fatalf("the device, asked on the other replica = %d %v, want 200 and connected", status, body)
	}
	status, body := caller.call(http.MethodPost, "/v1/device/commands", `{"command":"ping"}`, nil)
	result, _ := body["result"].(map[string]any)
	if status != http.StatusOK || result["did"] != "ping" {
		t.Fatalf("a command sent to the other replica = %d %v, want 200 and the device's reply", status, body)
	}
	if holder.Sockets.Len() != 1 || other.Sockets.Len() != 0 {
		t.Errorf("sockets: holder %d, other %d, want 1 and 0", holder.Sockets.Len(), other.Sockets.Len())
	}
}

// A command sent to one replica reaches a device whose socket is open on
// another: the two share nothing but Redis.
func TestACommandSentToOneReplicaReachesADeviceOnAnother(t *testing.T) {
	redisClient := redistest.New(t)
	prefix := redistest.Prefix(t)

	holder, other := twoReplicas(t, func() ws.Backplane { return redis.NewBackplane(redisClient, prefix) })
	commandReachesTheOtherReplica(t, holder, other)
}

// Without Redis the replicas share it through Postgres.
func TestACommandSentToOneReplicaReachesADeviceOnAnotherThroughPostgres(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	if err := backplane.Install(t.Context(), pool); err != nil {
		t.Fatalf("Install() = %v", err)
	}

	holder, other := twoReplicas(t, func() ws.Backplane {
		return backplane.New(pool, slog.New(slog.DiscardHandler), socketBackplane)
	})
	commandReachesTheOtherReplica(t, holder, other)
}
