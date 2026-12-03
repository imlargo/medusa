// Package events streams server-sent events to signed-in users and decides
// who may read which topics.
package events

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/imlargo/sse"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/apperr"
	"github.com/imlargo/medusa/auth"
)

var (
	// ErrPublishFailed: the event could not be appended to the log.
	ErrPublishFailed = apperr.Internal("events.publish_failed", "could not publish the event")

	// ErrUsersOnly: the caller is not a user, and the stream is a user's.
	ErrUsersOnly = apperr.PermissionDenied("events.users_only", "only a signed-in user has an event stream")

	// ErrTicketWithIdempotencyKey: a ticket was asked for with an
	// Idempotency-Key. The answer would be stored to be sent again, and a
	// ticket that is sent again is one that was already used.
	ErrTicketWithIdempotencyKey = apperr.Invalid("events.ticket_with_idempotency_key", "a ticket cannot be requested with an Idempotency-Key: every request gets a new one")
)

// Handler streams server-sent events to authenticated users.
//
// The whole transport (headers, flushing, heartbeats, write deadlines,
// reconnection and replay) belongs to the sse package. What is left here is the
// only part that is application-specific: deciding who may read which topics.
type Handler struct {
	broker    *sse.Broker
	lifecycle *sse.Lifecycle
	jwt       *auth.JWT[int64]
	tickets   *auth.Tickets

	// ticketSession is how long a stream opened with a ticket lasts.
	ticketSession time.Duration
}

// NewHandler wires a handler onto an existing broker. The lifecycle is
// what lets shutdown drain open streams instead of severing them. A stream
// opened with a ticket ends after ticketSession, the lifetime of an access
// token: the ticket does not carry the expiry of the token that bought it,
// so such a stream can outlast that token by up to one lifetime.
func NewHandler(broker *sse.Broker, lifecycle *sse.Lifecycle, jwtAuth *auth.JWT[int64], tickets *auth.Tickets, ticketSession time.Duration) *Handler {
	return &Handler{
		broker:        broker,
		lifecycle:     lifecycle,
		jwt:           jwtAuth,
		tickets:       tickets,
		ticketSession: ticketSession,
	}
}

// UserTopic is the topic a single user's events are published to.
// Publishing to user.42.notifications reaches exactly user 42.
func UserTopic(userID int64, kind string) sse.Topic {
	return sse.MustTopic(fmt.Sprintf("user.%d.%s", userID, kind))
}

// TicketInput is the input of a ticket request. It takes no body.
type TicketInput struct {
	IdempotencyKey string `header:"Idempotency-Key" doc:"Not accepted on this route: every request gets a new ticket"`
}

// StreamTicket is what a client trades for one stream.
type StreamTicket struct {
	Ticket    string    `json:"ticket" doc:"Send it once, as the ticket query parameter of the stream"`
	ExpiresAt time.Time `json:"expires_at" doc:"When the ticket stops working if it was not used"`
}

// Ticket returns a ticket that opens one stream as the signed-in user:
// POST /v1/events/ticket
//
// A browser's EventSource cannot send an Authorization header, and an
// access token in the URL stays in logs and histories for as long as it
// works. The ticket is in the URL instead: it works once, for seconds.
func (h *Handler) Ticket(ctx context.Context, in *TicketInput) (*StreamTicket, error) {
	// The protected group stores the answer of a request that carries the
	// header, to send it again: the ticket would sit in that table in the
	// clear, and a client that repeated its key would get a spent one.
	if in.IdempotencyKey != "" {
		return nil, ErrTicketWithIdempotencyKey
	}

	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		// Only reachable if the route is registered without auth.Middleware.
		return nil, medusa.ErrMissingCredentials
	}
	if principal.Kind != auth.KindUser {
		return nil, ErrUsersOnly
	}

	ticket, err := h.tickets.Issue(ctx, principal)
	if err != nil {
		return nil, err
	}
	return &StreamTicket{Ticket: ticket.Value, ExpiresAt: ticket.ExpiresAt}, nil
}

type grantKey struct{}

// Where a client says which event it saw last: the header an EventSource
// sends when it reconnects by itself, and the query parameter for a new
// EventSource, which cannot set headers.
const (
	lastEventIDHeader = "Last-Event-ID"
	lastEventIDParam  = "last_event_id"
)

// Stream is the SSE endpoint: GET /v1/events
//
// It is registered without the JWT middleware on purpose: it also takes a
// ticket, and it needs the credential's own expiry to end the stream when
// the credential does. It authenticates before the stream starts, so a
// request that is refused gets the same problem document as any other
// route, and hands the grant to the library through the request's context.
func (h *Handler) Stream() gin.HandlerFunc {
	stream := h.broker.Handler(
		sse.WithAuthorizer(func(r *http.Request) (sse.Grant, error) {
			grant, ok := r.Context().Value(grantKey{}).(sse.Grant)
			if !ok {
				return sse.Grant{}, sse.Unauthorized("not authenticated")
			}
			return grant, nil
		}),
		sse.WithLifecycle(h.lifecycle),
	)

	return func(c *gin.Context) {
		userID, deadline, err := h.authenticate(c.Request)
		if err != nil {
			medusa.AbortWithError(c, err)
			return
		}

		// A ticket opens one connection, so a browser cannot let its
		// EventSource reconnect by itself: it opens a new one with a new
		// ticket, and a new EventSource sends no Last-Event-ID. The cursor
		// comes in the URL then, and resuming works as with the header.
		if c.Request.Header.Get(lastEventIDHeader) == "" {
			if cursor := c.Query(lastEventIDParam); cursor != "" {
				c.Request.Header.Set(lastEventIDHeader, cursor)
			}
		}

		// The caller is confined to their own topics. A subscriber asking
		// for anything outside user.<id>.> gets it reported as denied
		// rather than silently dropped.
		grant := sse.Grant{
			Identity: fmt.Sprintf("user:%d", userID),
			Filters:  []sse.Filter{sse.MustFilter(fmt.Sprintf("user.%d.>", userID))},
			// End the stream when the credential expires. The client
			// reconnects with a fresh one and resumes from its cursor, so
			// nothing is missed.
			Deadline: deadline,
		}
		stream.ServeHTTP(c.Writer, c.Request.WithContext(context.WithValue(c.Request.Context(), grantKey{}, grant)))
	}
}

// authenticate says who opens the stream and until when: from the access
// token in the Authorization header, or from a ticket in the query string
// for a client that cannot set headers. An access token in the URL is not
// accepted: a URL ends up in logs, histories and Referer headers.
func (h *Handler) authenticate(r *http.Request) (userID int64, deadline time.Time, err error) {
	// Another scheme (the Basic of a proxy in front of a staging site) is
	// not this app's credential: the ticket is still looked at.
	scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if found && strings.EqualFold(scheme, "bearer") {
		claims, parseErr := h.jwt.Parse(strings.TrimSpace(token))
		if parseErr != nil {
			return 0, time.Time{}, auth.ErrInvalidToken.WithCause(parseErr)
		}
		return claims.Subject, claims.ExpiresAt, nil
	}

	principal, err := h.tickets.Authenticate(r)
	switch {
	case errors.Is(err, auth.ErrNoCredentials) && r.Header.Get("Authorization") != "":
		return 0, time.Time{}, medusa.ErrMalformedCredentials
	case errors.Is(err, auth.ErrNoCredentials):
		return 0, time.Time{}, medusa.ErrMissingCredentials
	case err != nil:
		return 0, time.Time{}, err
	}

	// A ticket issued to something that is not one of this app's users.
	if principal.Kind != auth.KindUser {
		return 0, time.Time{}, auth.ErrInvalidTicket.WithCause(fmt.Errorf("the ticket belongs to a %s, not a user", principal.Kind))
	}
	userID, err = strconv.ParseInt(principal.Subject, 10, 64)
	if err != nil {
		return 0, time.Time{}, auth.ErrInvalidTicket.WithCause(fmt.Errorf("the ticket's subject %q is not a user ID: %w", principal.Subject, err))
	}
	return userID, time.Now().Add(h.ticketSession), nil
}

// PublishInput is the input of a publish call.
type PublishInput struct {
	Body struct {
		Event string `json:"event" minLength:"1" doc:"The name of the event, as the stream reports it"`
		Data  any    `json:"data" doc:"The event's payload"`
	}
}

// Published reports where an event landed in the log.
type Published struct {
	Offset uint64 `json:"offset"`
}

// Publish sends a notification to the signed-in user's own stream.
//
// It exists to make the stream easy to try out; a real application would
// publish from the service that owns the event, not from an HTTP handler.
func (h *Handler) Publish(ctx context.Context, in *PublishInput) (*Published, error) {
	userID, ok := auth.SubjectFrom[int64](ctx)
	if !ok {
		// Only reachable if the route is registered without auth.Middleware.
		return nil, medusa.ErrMissingCredentials
	}

	offset, err := h.broker.Publish(ctx, UserTopic(userID, "notifications"), in.Body.Data, sse.Name(in.Body.Event))
	if err != nil {
		return nil, ErrPublishFailed.WithCause(err)
	}

	return &Published{Offset: uint64(offset)}, nil
}
