package device

import "github.com/imlargo/medusa/apperr"

var (
	// ErrUsersOnly: the caller is not a user, and a device is a user's.
	ErrUsersOnly = apperr.PermissionDenied("device.users_only", "only a signed-in user has a device")

	// ErrTicketWithIdempotencyKey: a ticket was asked for with an
	// Idempotency-Key. The answer would be stored to be sent again, and a
	// ticket that is sent again is one that was already used.
	ErrTicketWithIdempotencyKey = apperr.Invalid("device.ticket_with_idempotency_key", "a ticket cannot be requested with an Idempotency-Key: every request gets a new one")

	// ErrInvalidReply: the device answered a command with something that
	// is not a reply of the protocol.
	ErrInvalidReply = apperr.Unavailable("device.invalid_reply", "the device answered with something that is not a reply")
)
