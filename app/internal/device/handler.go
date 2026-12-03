// Package device connects a user's device over a websocket and sends it
// commands: the user asks any replica, and the replica that holds the socket
// delivers the command and routes the device's reply back.
package device

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/auth"
	"github.com/imlargo/medusa/ws"
)

// commandTimeout is how long a command waits for the device's reply.
const commandTimeout = 5 * time.Second

// StatusExpired is the status a socket is closed with when it has been open
// for as long as the credential that bought its ticket lasts. The device
// gets a new ticket, which takes a valid access token, and connects again.
const StatusExpired websocket.StatusCode = 4001

// Handler serves the device's socket and the routes that talk to it.
type Handler struct {
	hub     *ws.Hub
	tickets *auth.Tickets

	// lifetime is how long a socket stays open.
	lifetime time.Duration
}

// NewHandler returns a handler whose sockets live in hub. The tickets are
// the ones that open a device's socket and nothing else. A socket is closed
// after lifetime, the lifetime of an access token: the ticket does not
// carry the expiry of the token that bought it, and a socket that never
// ended would outlive a sign-out, a password reset and the account itself.
func NewHandler(hub *ws.Hub, tickets *auth.Tickets, lifetime time.Duration) *Handler {
	return &Handler{hub: hub, tickets: tickets, lifetime: lifetime}
}

// A user has one device connected at a time: the key of its socket is the
// user. Connecting another closes the one before.
func socketKey(userID int64) string { return "device:" + strconv.FormatInt(userID, 10) }

// What travels on the socket, as JSON text messages. The API sends a
// command; the device answers with a reply that carries the same id.
type (
	command struct {
		ID   string         `json:"id"`
		Name string         `json:"command"`
		Args map[string]any `json:"args,omitempty"`
	}

	reply struct {
		ID     string `json:"id"`
		Result any    `json:"result"`
	}
)

// TicketInput is the input of a ticket request. It takes no body.
type TicketInput struct {
	IdempotencyKey string `header:"Idempotency-Key" doc:"Not accepted on this route: every request gets a new ticket"`
}

// SocketTicket is what a device trades for one connection.
type SocketTicket struct {
	Ticket    string    `json:"ticket" doc:"Send it once, as the ticket query parameter of the socket"`
	ExpiresAt time.Time `json:"expires_at" doc:"When the ticket stops working if it was not used"`
}

// Ticket returns a ticket that opens one socket as the signed-in user:
// POST /v1/device/ticket
//
// A browser's WebSocket cannot send an Authorization header, and an access
// token in the URL stays in logs and histories for as long as it works. The
// ticket is in the URL instead: it works once, for seconds.
func (h *Handler) Ticket(ctx context.Context, in *TicketInput) (*SocketTicket, error) {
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
	return &SocketTicket{Ticket: ticket.Value, ExpiresAt: ticket.ExpiresAt}, nil
}

// Socket is the websocket endpoint: GET /v1/device/socket?ticket=
//
// It is registered without the JWT middleware: the ticket is its only
// credential, and it is checked before the upgrade, so a request that is
// refused gets the same problem document as any other route.
func (h *Handler) Socket() gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, err := h.authenticate(c)
		if err != nil {
			medusa.AbortWithError(c, err)
			return
		}
		h.hub.Serve(c.Writer, c.Request, socketKey(userID), func(ctx context.Context, conn *ws.Conn) error {
			expiry := time.AfterFunc(h.lifetime, func() { conn.Close(StatusExpired, "expired") })
			defer expiry.Stop()
			return serve(ctx, conn)
		})
	}
}

// authenticate says whose device connects, from the ticket in the query.
func (h *Handler) authenticate(c *gin.Context) (int64, error) {
	principal, err := h.tickets.Authenticate(c.Request)
	switch {
	case errors.Is(err, auth.ErrNoCredentials):
		return 0, medusa.ErrMissingCredentials
	case err != nil:
		return 0, err
	}

	// A ticket issued to something that is not one of this app's users.
	if principal.Kind != auth.KindUser {
		return 0, auth.ErrInvalidTicket.WithCause(fmt.Errorf("the ticket belongs to a %s, not a user", principal.Kind))
	}
	userID, err := strconv.ParseInt(principal.Subject, 10, 64)
	if err != nil {
		return 0, auth.ErrInvalidTicket.WithCause(fmt.Errorf("the ticket's subject %q is not a user ID: %w", principal.Subject, err))
	}
	return userID, nil
}

// serve reads what the device sends for as long as its socket is open. The
// only thing a device sends is the reply to a command, which goes to the
// request that waits for it, on whichever replica that is.
func serve(ctx context.Context, conn *ws.Conn) error {
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}

		var answer reply
		if err := json.Unmarshal(data, &answer); err != nil || answer.ID == "" {
			// Not a reply: this protocol has nothing else to read.
			continue
		}
		conn.Resolve(answer.ID, data)
	}
}

// Status says whether the signed-in user's device is connected.
type Status struct {
	Connected bool `json:"connected" doc:"Whether the device has a socket open, on any replica"`
}

// Status reports whether the caller's device is connected: GET /v1/device
func (h *Handler) Status(ctx context.Context, _ *struct{}) (*Status, error) {
	userID, ok := auth.SubjectFrom[int64](ctx)
	if !ok {
		// Only reachable if the route is registered without auth.Middleware.
		return nil, medusa.ErrMissingCredentials
	}

	connected, err := h.hub.Connected(ctx, socketKey(userID))
	if err != nil {
		return nil, err
	}
	return &Status{Connected: connected}, nil
}

// CommandInput is the input of a command for the device.
type CommandInput struct {
	Body struct {
		Command string         `json:"command" minLength:"1" maxLength:"64" doc:"What the device is asked to do"`
		Args    map[string]any `json:"args,omitempty" doc:"The command's arguments"`
	}
}

// CommandResult is what the device answered.
type CommandResult struct {
	Result any `json:"result" doc:"The reply of the device, as it sent it"`
}

// Command sends a command to the caller's device and answers with the
// device's reply: POST /v1/device/commands
//
// The device may be connected to another replica: the hub finds it. A
// device that is not connected answers 422 ws.not_connected, and one that
// does not reply in time 503 ws.no_reply, after which the command may still
// have run. When the replicas cannot reach each other it is 503
// ws.unavailable.
func (h *Handler) Command(ctx context.Context, in *CommandInput) (*CommandResult, error) {
	userID, ok := auth.SubjectFrom[int64](ctx)
	if !ok {
		// Only reachable if the route is registered without auth.Middleware.
		return nil, medusa.ErrMissingCredentials
	}

	// The id pairs the reply with this command, among the commands that
	// wait on the same socket.
	id := rand.Text()
	frame, err := json.Marshal(command{ID: id, Name: in.Body.Command, Args: in.Body.Args})
	if err != nil {
		return nil, fmt.Errorf("encode the command: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	raw, err := h.hub.Request(ctx, socketKey(userID), id, frame)
	if err != nil {
		return nil, err
	}

	var answer reply
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, ErrInvalidReply.WithCause(err)
	}
	return &CommandResult{Result: answer.Result}, nil
}
