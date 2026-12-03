package auth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/imlargo/medusa/apperr"
)

// ErrInvalidTicket: the ticket is unknown, expired or was already used. The
// client asks for a new one.
var ErrInvalidTicket = apperr.Unauthenticated("auth.invalid_ticket", "invalid, expired or already used ticket")

// DefaultTicketTTL is long enough for a client to open the connection it
// asked the ticket for, and short enough that a ticket found in a log is
// already useless.
const DefaultTicketTTL = 30 * time.Second

// MethodTicket is the [Principal.Method] of a caller who presented a ticket.
const MethodTicket = "ticket"

// TicketParam is the query parameter [Tickets.Authenticate] reads.
const TicketParam = "ticket"

// maxTicketLength bounds what is hashed and looked up. A ticket is 26
// characters.
const maxTicketLength = 128

// TicketStore keeps tickets until they are used. [NewMemoryTicketStore] is
// one for a single process; with several replicas the store has to be
// shared, such as the redis battery's OneTime, because the replica that
// opens the stream is not always the one that issued the ticket.
type TicketStore interface {
	// Put stores value under key for ttl.
	Put(ctx context.Context, key string, value []byte, ttl time.Duration) error

	// Take returns the value under key and removes it, as one atomic step:
	// of two calls with the same key at most one finds it. found is false
	// for a key that is unknown, expired or already taken.
	Take(ctx context.Context, key string) (value []byte, found bool, err error)
}

// Ticket is a ticket as its client receives it.
type Ticket struct {
	// Value is what the client sends back, once.
	Value string

	// ExpiresAt is when it stops working if it was not used.
	ExpiresAt time.Time
}

// Tickets issues single-use tickets: short-lived, opaque values a client
// trades for one connection where it cannot send its credential in a
// header, as a browser's EventSource or WebSocket cannot.
//
// The alternative, the access token in the URL, leaves a credential that
// works for minutes in proxy and access logs, browser history and Referer
// headers. A ticket is in the URL too, but it works once and for seconds:
// by the time anyone reads it in a log, the connection it opened has used
// it up.
//
// The client asks for a ticket on an authenticated route and connects with
// it:
//
//	// POST /v1/events/ticket, behind auth.Middleware
//	ticket, err := tickets.Issue(ctx, principal)
//
//	// GET /v1/events?ticket=...
//	principal, err := tickets.Authenticate(r)
//
// The store holds the hash of a ticket, never its value, and the principal
// it was issued to: a ticket opens a connection as that principal and
// nothing else.
type Tickets struct {
	store TicketStore
	ttl   time.Duration
}

// NewTickets issues tickets that work for ttl, kept in store. It panics on a
// nil store or a ttl that is not positive, which are wiring mistakes.
func NewTickets(store TicketStore, ttl time.Duration) *Tickets {
	if store == nil {
		panic("auth: NewTickets needs a store")
	}
	if ttl <= 0 {
		panic("auth: NewTickets needs a positive ttl")
	}
	return &Tickets{store: store, ttl: ttl}
}

// storedTicket is what the store keeps under a ticket's hash.
type storedTicket struct {
	Kind      Kind      `json:"kind"`
	Subject   string    `json:"subject"`
	Tenant    string    `json:"tenant,omitempty"`
	Scopes    []string  `json:"scopes,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Issue returns a ticket that authenticates one connection as p.
func (t *Tickets) Issue(ctx context.Context, p Principal) (Ticket, error) {
	// 26 characters of base32: 130 bits from crypto/rand.
	ticket := Ticket{Value: rand.Text(), ExpiresAt: time.Now().Add(t.ttl)}

	value, err := json.Marshal(storedTicket{
		Kind:      p.Kind,
		Subject:   p.Subject,
		Tenant:    p.Tenant,
		Scopes:    p.Scopes,
		ExpiresAt: ticket.ExpiresAt,
	})
	if err != nil {
		return Ticket{}, fmt.Errorf("auth: encode ticket: %w", err)
	}
	if err := t.store.Put(ctx, HashToken(ticket.Value), value, t.ttl); err != nil {
		return Ticket{}, fmt.Errorf("auth: store ticket: %w", err)
	}
	return ticket, nil
}

// Redeem uses ticket up and returns the principal it was issued to, with
// [MethodTicket] as its method. A ticket that is unknown, expired or
// already used is [ErrInvalidTicket]; any other error is the store's.
func (t *Tickets) Redeem(ctx context.Context, ticket string) (Principal, error) {
	if ticket == "" || len(ticket) > maxTicketLength {
		return Principal{}, ErrInvalidTicket
	}

	value, found, err := t.store.Take(ctx, HashToken(ticket))
	if err != nil {
		return Principal{}, fmt.Errorf("auth: take ticket: %w", err)
	}
	if !found {
		return Principal{}, ErrInvalidTicket
	}

	var stored storedTicket
	if err := json.Unmarshal(value, &stored); err != nil {
		return Principal{}, fmt.Errorf("auth: decode ticket: %w", err)
	}
	// A store may keep a value a little past its time.
	if !time.Now().Before(stored.ExpiresAt) {
		return Principal{}, ErrInvalidTicket
	}

	return Principal{
		Kind:    stored.Kind,
		Subject: stored.Subject,
		Tenant:  stored.Tenant,
		Scopes:  stored.Scopes,
		Method:  MethodTicket,
	}, nil
}

// Authenticate reads the ticket from the "ticket" query parameter and
// redeems it, so Tickets is an [Authenticator]: a websocket or stream route
// takes auth.Middleware(tickets), or tries it after the bearer token. A
// request without the parameter is [ErrNoCredentials].
func (t *Tickets) Authenticate(r *http.Request) (Principal, error) {
	ticket := r.URL.Query().Get(TicketParam)
	if ticket == "" {
		return Principal{}, ErrNoCredentials
	}
	return t.Redeem(r.Context(), ticket)
}

var _ Authenticator = (*Tickets)(nil)

// MemoryTicketStore is a [TicketStore] in the memory of one process. Use it
// for one replica and in tests: a ticket issued by one process is unknown
// to every other, and none survives a restart.
type MemoryTicketStore struct {
	mu      sync.Mutex
	tickets map[string]memoryTicket
	swept   time.Time
}

type memoryTicket struct {
	value     []byte
	expiresAt time.Time
}

// sweepInterval is how often Put drops the tickets nobody used.
const sweepInterval = time.Second

// NewMemoryTicketStore returns an empty store.
func NewMemoryTicketStore() *MemoryTicketStore {
	return &MemoryTicketStore{tickets: map[string]memoryTicket{}}
}

var _ TicketStore = (*MemoryTicketStore)(nil)

// Put stores value under key for ttl.
func (s *MemoryTicketStore) Put(_ context.Context, key string, value []byte, ttl time.Duration) error {
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	// Tickets that were never used are only removed here, so the map is
	// bounded by what is issued in a ttl plus a sweep interval.
	if now.Sub(s.swept) >= sweepInterval {
		for k, ticket := range s.tickets {
			if !now.Before(ticket.expiresAt) {
				delete(s.tickets, k)
			}
		}
		s.swept = now
	}

	s.tickets[key] = memoryTicket{value: value, expiresAt: now.Add(ttl)}
	return nil
}

// Take returns the value under key and removes it.
func (s *MemoryTicketStore) Take(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ticket, found := s.tickets[key]
	if !found {
		return nil, false, nil
	}
	delete(s.tickets, key)
	if !time.Now().Before(ticket.expiresAt) {
		return nil, false, nil
	}
	return ticket.value, true, nil
}
