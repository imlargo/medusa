package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/auth"
)

var ada = auth.Principal{
	Kind:    auth.KindUser,
	Subject: "42",
	Tenant:  "acme",
	Scopes:  []string{"events:read"},
	Method:  auth.MethodJWT,
}

func TestATicketOpensOneConnectionAsItsPrincipal(t *testing.T) {
	t.Parallel()
	tickets := auth.NewTickets(auth.NewMemoryTicketStore(), "events.stream", time.Minute)
	ctx := t.Context()

	before := time.Now()
	ticket, err := tickets.Issue(ctx, ada)
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}
	if len(ticket.Value) < 26 {
		t.Errorf("the ticket is %q, want at least 130 random bits", ticket.Value)
	}
	if ticket.ExpiresAt.Before(before.Add(time.Minute)) || ticket.ExpiresAt.After(time.Now().Add(time.Minute)) {
		t.Errorf("ExpiresAt = %s, want a minute from now", ticket.ExpiresAt)
	}

	got, err := tickets.Redeem(ctx, ticket.Value)
	if err != nil {
		t.Fatalf("Redeem() = %v", err)
	}
	if got.Kind != ada.Kind || got.Subject != ada.Subject || got.Tenant != ada.Tenant || !slices.Equal(got.Scopes, ada.Scopes) {
		t.Errorf("Redeem() = %+v, want who the ticket was issued to", got)
	}
	if got.Method != auth.MethodTicket {
		t.Errorf("Method = %q, want %q: the connection authenticated with a ticket", got.Method, auth.MethodTicket)
	}

	// Single use: whoever reads it in a log afterwards holds nothing.
	if _, err := tickets.Redeem(ctx, ticket.Value); !errors.Is(err, auth.ErrInvalidTicket) {
		t.Errorf("Redeem() of a used ticket = %v, want ErrInvalidTicket", err)
	}
}

func TestATicketThatCannotBeRedeemedIsInvalid(t *testing.T) {
	t.Parallel()
	tickets := auth.NewTickets(auth.NewMemoryTicketStore(), "events.stream", 20*time.Millisecond)
	ctx := t.Context()

	expired, err := tickets.Issue(ctx, ada)
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	tests := map[string]string{
		"expired":  expired.Value,
		"unknown":  "AAAAAAAAAAAAAAAAAAAAAAAAAA",
		"empty":    "",
		"too long": strings.Repeat("A", 4096),
	}
	for name, value := range tests {
		_, err := tickets.Redeem(ctx, value)
		if !errors.Is(err, auth.ErrInvalidTicket) {
			t.Errorf("%s: Redeem() = %v, want ErrInvalidTicket", name, err)
		}
		if apperr.From(err).Kind() != apperr.KindUnauthenticated {
			t.Errorf("%s: the error's kind is %v, want unauthenticated (a 401)", name, apperr.From(err).Kind())
		}
	}
}

// Two connections that present the same ticket at once: one of them is the
// client, the other is not, and only one gets in.
func TestATicketPresentedTwiceAtOnceIsRedeemedOnce(t *testing.T) {
	t.Parallel()
	tickets := auth.NewTickets(auth.NewMemoryTicketStore(), "events.stream", time.Minute)
	ctx := t.Context()

	ticket, err := tickets.Issue(ctx, ada)
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}

	const attempts = 32
	results := make(chan error, attempts)
	var start sync.WaitGroup
	start.Add(1)
	for range attempts {
		go func() {
			start.Wait()
			_, err := tickets.Redeem(ctx, ticket.Value)
			results <- err
		}()
	}
	start.Done()

	redeemed := 0
	for range attempts {
		switch err := <-results; {
		case err == nil:
			redeemed++
		case !errors.Is(err, auth.ErrInvalidTicket):
			t.Errorf("Redeem() = %v, want nil or ErrInvalidTicket", err)
		}
	}
	if redeemed != 1 {
		t.Errorf("the ticket was redeemed %d times, want 1", redeemed)
	}
}

// recordingStore keeps what Tickets hands to its store.
type recordingStore struct {
	auth.TicketStore
	keys   []string
	values [][]byte
}

func (s *recordingStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	s.keys = append(s.keys, key)
	s.values = append(s.values, value)
	return s.TicketStore.Put(ctx, key, value, ttl)
}

// A leaked store gives no usable ticket.
func TestTheStoreNeverSeesTheTicket(t *testing.T) {
	t.Parallel()
	store := &recordingStore{TicketStore: auth.NewMemoryTicketStore()}
	tickets := auth.NewTickets(store, "events.stream", time.Minute)

	ticket, err := tickets.Issue(t.Context(), ada)
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}
	if len(store.keys) != 1 || len(store.keys[0]) != 64 {
		t.Fatalf("the ticket is stored under %q, want one SHA-256 in hex", store.keys)
	}
	if strings.Contains(store.keys[0], ticket.Value) || strings.Contains(string(store.values[0]), ticket.Value) {
		t.Error("the store was given the ticket's value")
	}
}

// failingStore is a store that cannot be reached.
type failingStore struct{ err error }

func (s failingStore) Put(context.Context, string, []byte, time.Duration) error { return s.err }
func (s failingStore) Take(context.Context, string) ([]byte, bool, error)       { return nil, false, s.err }

// A store that is down is this service's failure, a 500: telling the client
// its ticket is invalid would send it for another one, forever.
func TestAStoreThatFailsIsNotAnInvalidTicket(t *testing.T) {
	t.Parallel()
	down := errors.New("connection refused")
	tickets := auth.NewTickets(failingStore{err: down}, "events.stream", time.Minute)

	if _, err := tickets.Issue(t.Context(), ada); !errors.Is(err, down) {
		t.Errorf("Issue() = %v, want the store's error", err)
	}
	_, err := tickets.Redeem(t.Context(), "AAAAAAAAAAAAAAAAAAAAAAAAAA")
	if !errors.Is(err, down) || errors.Is(err, auth.ErrInvalidTicket) {
		t.Errorf("Redeem() = %v, want the store's error and not ErrInvalidTicket", err)
	}
}

func TestTicketsAuthenticateARequestByItsQueryParameter(t *testing.T) {
	t.Parallel()
	tickets := auth.NewTickets(auth.NewMemoryTicketStore(), "events.stream", time.Minute)

	ticket, err := tickets.Issue(t.Context(), ada)
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}

	without := httptest.NewRequest(http.MethodGet, "/v1/events", nil)
	if _, err := tickets.Authenticate(without); !errors.Is(err, auth.ErrNoCredentials) {
		t.Errorf("Authenticate() without a ticket = %v, want ErrNoCredentials, so the next authenticator is tried", err)
	}

	with := httptest.NewRequest(http.MethodGet, "/v1/events?"+auth.TicketParam+"="+ticket.Value, nil)
	got, err := tickets.Authenticate(with)
	if err != nil || got.Subject != ada.Subject {
		t.Errorf("Authenticate() = %+v, %v, want the ticket's principal", got, err)
	}
	if _, err := tickets.Authenticate(with); !errors.Is(err, auth.ErrInvalidTicket) {
		t.Errorf("Authenticate() with the same ticket again = %v, want ErrInvalidTicket", err)
	}
}

// One store, two kinds of connection: a ticket asked for the event stream
// must not open the chat socket.
func TestATicketOnlyOpensWhatItWasIssuedFor(t *testing.T) {
	t.Parallel()
	store := auth.NewMemoryTicketStore()
	stream := auth.NewTickets(store, "events.stream", time.Minute)
	socket := auth.NewTickets(store, "chat.socket", time.Minute)
	ctx := t.Context()

	ticket, err := stream.Issue(ctx, ada)
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}
	if _, err := socket.Redeem(ctx, ticket.Value); !errors.Is(err, auth.ErrInvalidTicket) {
		t.Errorf("Redeem() by another purpose = %v, want ErrInvalidTicket", err)
	}
	// And asking the wrong one did not use it up.
	if _, err := stream.Redeem(ctx, ticket.Value); err != nil {
		t.Errorf("Redeem() by its own purpose = %v, want it still valid", err)
	}
}

// A ticket that could buy the next ticket would keep a session open with no
// credential ever shown again.
func TestATicketIsNotIssuedToWhoeverCannotHoldOne(t *testing.T) {
	t.Parallel()
	tickets := auth.NewTickets(auth.NewMemoryTicketStore(), "events.stream", time.Minute)
	ctx := t.Context()

	first, err := tickets.Issue(ctx, ada)
	if err != nil {
		t.Fatalf("Issue() = %v", err)
	}
	byTicket, err := tickets.Redeem(ctx, first.Value)
	if err != nil {
		t.Fatalf("Redeem() = %v", err)
	}

	refused := map[string]auth.Principal{
		"a principal that authenticated with a ticket": byTicket,
		"a principal without a subject":                {Kind: auth.KindUser},
	}
	for name, principal := range refused {
		_, err := tickets.Issue(ctx, principal)
		if err == nil {
			t.Errorf("Issue() to %s = nil, want an error", name)
		}
		// A wiring mistake, not something the client did: a 500.
		if _, declared := errors.AsType[*apperr.Error](err); declared {
			t.Errorf("Issue() to %s = %v, want a plain error", name, err)
		}
	}
}

func TestTheMemoryStoreGivesAValueOnceAndUntilItExpires(t *testing.T) {
	t.Parallel()
	store := auth.NewMemoryTicketStore()
	ctx := t.Context()

	if err := store.Put(ctx, "short", []byte("a"), 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "long", []byte("b"), time.Minute); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)

	if _, found, _ := store.Take(ctx, "short"); found {
		t.Error("Take() found a value past its ttl")
	}
	value, found, err := store.Take(ctx, "long")
	if err != nil || !found || string(value) != "b" {
		t.Errorf("Take() = %q, %v, %v, want the value that has not expired", value, found, err)
	}
	if _, found, _ := store.Take(ctx, "long"); found {
		t.Error("Take() found a value twice")
	}
}

func TestNewTicketsRefusesAWiringMistake(t *testing.T) {
	t.Parallel()

	tests := map[string]func(){
		"no store":       func() { auth.NewTickets(nil, "events.stream", time.Minute) },
		"no purpose":     func() { auth.NewTickets(auth.NewMemoryTicketStore(), "", time.Minute) },
		"no ttl":         func() { auth.NewTickets(auth.NewMemoryTicketStore(), "events.stream", 0) },
		"a negative ttl": func() { auth.NewTickets(auth.NewMemoryTicketStore(), "events.stream", -time.Second) },
	}
	for name, build := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				if recover() == nil {
					t.Error("it did not panic")
				}
			}()
			build()
		})
	}
}
