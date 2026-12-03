package bootstrap

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/postgres/onetime"
	"github.com/imlargo/medusa/postgres/pgtest"
	"github.com/imlargo/medusa/redis/redistest"

	"github.com/imlargo/medusa/app/internal/config"
	"github.com/imlargo/medusa/app/internal/database/migrations"
	"github.com/imlargo/medusa/app/internal/events"
)

// streamClient talks to a running API as one user.
type streamClient struct {
	t      *testing.T
	ctx    context.Context
	base   string
	access string
}

func newStreamClient(t *testing.T, c *Container) *streamClient {
	t.Helper()
	server := httptest.NewServer(newRouter(c))
	t.Cleanup(server.Close)

	access, err := c.JWT.Sign(42, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("sign a token: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return &streamClient{t: t, ctx: ctx, base: server.URL, access: access}
}

// open sends a request and returns its response, the body still open.
func (s *streamClient) open(method, path string, header http.Header) *http.Response {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.ctx, method, s.base+path, nil)
	if err != nil {
		s.t.Fatalf("build %s %s: %v", method, path, err)
	}
	if method == http.MethodGet {
		req.Header.Set("Accept", "text/event-stream")
	}
	for name, values := range header {
		req.Header[name] = values
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	s.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// do sends a request and returns the status, whether the answer is an
// event stream, and its body when it is not.
func (s *streamClient) do(method, path string, header http.Header) (status int, stream bool, body map[string]any) {
	s.t.Helper()
	resp := s.open(method, path, header)
	defer func() { _ = resp.Body.Close() }()

	body = map[string]any{}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return resp.StatusCode, true, body
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		s.t.Fatalf("%s %s: the body is not JSON: %v", method, path, err)
	}
	return resp.StatusCode, false, body
}

func (s *streamClient) bearer() http.Header {
	return http.Header{"Authorization": {"Bearer " + s.access}}
}

// ticket asks for a ticket and returns the stream's path with it.
func (s *streamClient) ticket() string {
	s.t.Helper()
	status, _, body := s.do(http.MethodPost, "/v1/events/ticket", s.bearer())
	ticket, _ := body["ticket"].(string)
	if status != http.StatusCreated || ticket == "" || body["expires_at"] == nil {
		s.t.Fatalf("a ticket = %d %v, want 201 with the ticket and when it expires", status, body)
	}
	return "/v1/events?" + url.Values{auth.TicketParam: {ticket}}.Encode()
}

// publish sends an event to the user's own stream.
func (s *streamClient) publish(data string) {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, s.base+"/v1/events/publish", strings.NewReader(fmt.Sprintf(`{"event":"note","data":%q}`, data)))
	if err != nil {
		s.t.Fatalf("build the publish request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.access)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("publish: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		s.t.Fatalf("publish = %d, want 201", resp.StatusCode)
	}
}

// received is one event of a stream: the id line that came with it, and
// its data.
type received struct {
	id   string
	data string
}

// events reads the events of an open stream until it closes.
func (s *streamClient) events(resp *http.Response) <-chan received {
	out := make(chan received, 64)
	go func() {
		defer close(out)
		var id string
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if value, ok := strings.CutPrefix(line, "id: "); ok {
				id = value
			}
			if value, ok := strings.CutPrefix(line, "data: "); ok {
				select {
				case out <- received{id: id, data: value}:
				case <-s.ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// A browser cannot send the Authorization header when it opens the stream.
// It asks for a ticket with its access token and opens the stream with the
// ticket, once. The access token itself is not accepted in the URL.
func TestTheEventStreamOpensWithATicketOnce(t *testing.T) {
	client := newStreamClient(t, newTestContainer(t, nil))

	if status, _, body := client.do(http.MethodPost, "/v1/events/ticket", nil); status != http.StatusUnauthorized {
		t.Fatalf("a ticket without a token = %d %v, want 401", status, body)
	}

	stream := client.ticket()
	if status, isStream, _ := client.do(http.MethodGet, stream, nil); status != http.StatusOK || !isStream {
		t.Fatalf("the stream with a ticket = %d, a stream: %v; want 200 and an event stream", status, isStream)
	}

	// The URL is now in the access log, and worth nothing.
	if status, _, body := client.do(http.MethodGet, stream, nil); status != http.StatusUnauthorized || body["code"] != auth.ErrInvalidTicket.Code() {
		t.Errorf("the stream with a used ticket = %d %v, want 401 %s", status, body, auth.ErrInvalidTicket.Code())
	}

	basic := http.Header{"Authorization": {"Basic c3RhZ2luZzpzdGFnaW5n"}}
	refused := map[string]struct {
		path   string
		header http.Header
		code   string
	}{
		"the access token in the URL":  {"/v1/events?access_token=" + client.access, nil, medusa.ErrMissingCredentials.Code()},
		"the access token as a ticket": {"/v1/events?ticket=" + client.access, nil, auth.ErrInvalidTicket.Code()},
		"a ticket nobody issued":       {"/v1/events?ticket=AAAAAAAAAAAAAAAAAAAAAAAAAA", nil, auth.ErrInvalidTicket.Code()},
		"nothing":                      {"/v1/events", nil, medusa.ErrMissingCredentials.Code()},
		"a bad token":                  {"/v1/events", http.Header{"Authorization": {"Bearer not-a-token"}}, auth.ErrInvalidToken.Code()},
		"another scheme and no ticket": {"/v1/events", basic, medusa.ErrMalformedCredentials.Code()},
	}
	for name, tt := range refused {
		if status, _, body := client.do(http.MethodGet, tt.path, tt.header); status != http.StatusUnauthorized || body["code"] != tt.code {
			t.Errorf("the stream with %s = %d %v, want 401 %s", name, status, body, tt.code)
		}
	}

	// The header still opens it, for clients that can send one.
	if status, isStream, _ := client.do(http.MethodGet, "/v1/events", client.bearer()); status != http.StatusOK || !isStream {
		t.Errorf("the stream with the Authorization header = %d, a stream: %v; want 200 and an event stream", status, isStream)
	}

	// A proxy in front of a staging site adds its own Authorization to
	// every request of the browser. It is not this app's credential, and
	// the ticket still opens the stream.
	if status, isStream, body := client.do(http.MethodGet, client.ticket(), basic); status != http.StatusOK || !isStream {
		t.Errorf("the stream with a ticket and a Basic header = %d %v, want 200 and an event stream", status, body)
	}
}

// The protected group stores the answer of a request sent with an
// Idempotency-Key, to send it again. A ticket must not be stored in the
// clear, and one that is sent again was already used.
func TestATicketIsNotIssuedWithAnIdempotencyKey(t *testing.T) {
	client := newStreamClient(t, newTestContainer(t, nil))

	header := client.bearer()
	header.Set("Idempotency-Key", "8b9c7a52-7c1d-4a55-9d0e-1f3e2a4b5c6d")
	status, _, body := client.do(http.MethodPost, "/v1/events/ticket", header)
	if status != http.StatusBadRequest || body["code"] != events.ErrTicketWithIdempotencyKey.Code() {
		t.Errorf("a ticket with an Idempotency-Key = %d %v, want 400 %s", status, body, events.ErrTicketWithIdempotencyKey.Code())
	}
	if body["ticket"] != nil {
		t.Errorf("the refusal carries a ticket: %v", body)
	}
}

// A ticket opens one connection, so a browser cannot let its EventSource
// reconnect by itself. It opens a new one with a new ticket and says in the
// URL which event it saw last, because a new EventSource sends no
// Last-Event-ID header. Nothing published in between is lost.
func TestANewTicketStreamResumesFromTheLastEventSeen(t *testing.T) {
	c := newTestContainer(t, nil)
	client := newStreamClient(t, c)
	t.Cleanup(func() {
		drainCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = c.EventsLifecycle.Shutdown(drainCtx)
	})

	first := client.open(http.MethodGet, client.ticket(), nil)
	if first.StatusCode != http.StatusOK {
		t.Fatalf("open the stream = %d, want 200", first.StatusCode)
	}
	incoming := client.events(first)

	// The stream delivers what is published after it attached, so publish
	// until it answers.
	var seen received
	for n := 1; seen.data == ""; n++ {
		client.publish(fmt.Sprintf("before-%d", n))
		wait := time.After(200 * time.Millisecond)
	waiting:
		for {
			select {
			case event, open := <-incoming:
				if !open {
					t.Fatal("the stream closed before a published event reached it")
				}
				// The stream also sends events of its own when it opens.
				if strings.Contains(event.data, "before-") {
					seen = event
					break waiting
				}
			case <-client.ctx.Done():
				t.Fatal("no published event reached the stream")
			case <-wait:
				break waiting
			}
		}
	}
	if seen.id == "" {
		t.Fatalf("the event %q came without an id to resume from", seen.data)
	}
	_ = first.Body.Close()

	client.publish("while-away")

	resumed := client.open(http.MethodGet, client.ticket()+"&"+url.Values{"last_event_id": {seen.id}}.Encode(), nil)
	defer func() { _ = resumed.Body.Close() }()
	if resumed.StatusCode != http.StatusOK {
		t.Fatalf("open the stream again = %d, want 200", resumed.StatusCode)
	}
	for event := range client.events(resumed) {
		if event.data == seen.data {
			t.Fatalf("the stream sent %s again: it did not resume after the event it was told about", event.data)
		}
		if strings.Contains(event.data, "while-away") {
			return
		}
	}
	t.Fatal("the event published while the client was away never arrived")
}

// With Redis the tickets are known to every replica: the one that opens
// the stream is not always the one that issued the ticket.
func TestATicketIssuedByOneReplicaIsRedeemedByAnother(t *testing.T) {
	redisClient := redistest.New(t)
	ticketIsRedeemedByAnotherReplica(t, func(c *Container) { c.RedisClient = redisClient })
}

// Without Redis they are known to every replica through Postgres, when the
// deployment asks for it.
func TestATicketIssuedByOneReplicaIsRedeemedByAnotherThroughPostgres(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	if err := onetime.Install(t.Context(), pool); err != nil {
		t.Fatalf("Install() = %v", err)
	}
	ticketIsRedeemedByAnotherReplica(t, func(c *Container) {
		c.DB = pool
		c.Config.Runtime.TicketStore = config.TicketStorePostgres
	})
}

// Postgres is used only when it is asked for: a replica with a database and
// no TICKET_STORE keeps its tickets to itself.
func TestTicketsStayInTheProcessUnlessTheDeploymentAsks(t *testing.T) {
	pool := pgtest.New(t, migrations.FS)
	replica := func() *Container {
		return newTestContainer(t, func(c *Container) { c.DB = pool })
	}

	ticket, err := replica().streamTickets().Issue(t.Context(), auth.Principal{Kind: auth.KindUser, Subject: "42", Method: auth.MethodJWT})
	if err != nil {
		t.Fatalf("Issue() = %v, want a ticket kept in memory: the table of the store is not installed", err)
	}
	if _, err := replica().streamTickets().Redeem(t.Context(), ticket.Value); err == nil {
		t.Error("Redeem() on another replica = nil, want the ticket unknown to it")
	}
}

// ticketIsRedeemedByAnotherReplica issues a ticket on one replica and
// redeems it on another, once. share gives a replica what the two have in
// common.
func ticketIsRedeemedByAnotherReplica(t *testing.T, share func(*Container)) {
	t.Helper()
	replica := func() *Container { return newTestContainer(t, share) }
	ada := auth.Principal{Kind: auth.KindUser, Subject: "42", Method: auth.MethodJWT}

	ticket, err := replica().streamTickets().Issue(t.Context(), ada)
	if err != nil {
		t.Fatalf("Issue() on one replica = %v", err)
	}

	other := replica().streamTickets()
	got, err := other.Redeem(t.Context(), ticket.Value)
	if err != nil || got.Subject != ada.Subject {
		t.Fatalf("Redeem() on another replica = %+v, %v, want the ticket's principal", got, err)
	}
	if _, err := other.Redeem(t.Context(), ticket.Value); err == nil {
		t.Error("Redeem() of a used ticket = nil, want it refused on every replica")
	}
	// A ticket of one kind does not open the other, wherever they are kept.
	stream, err := replica().streamTickets().Issue(t.Context(), ada)
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}
	if _, err := replica().socketTickets().Redeem(t.Context(), stream.Value); err == nil {
		t.Error("Redeem() of a stream ticket as a socket ticket = nil, want it refused")
	}

	// A sign-in at a provider started on one replica is finished on
	// another: its flow is kept in the same place.
	if err := replica().signInStore().Put(t.Context(), "flow", []byte("state"), time.Minute); err != nil {
		t.Fatalf("Put() of a sign-in in progress = %v", err)
	}
	if value, found, err := replica().signInStore().Take(t.Context(), "flow"); err != nil || !found || string(value) != "state" {
		t.Errorf("Take() on another replica = %q, %v, %v, want the sign-in the first one kept", value, found, err)
	}
}
