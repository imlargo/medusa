package session

import "github.com/imlargo/medusa/apperr"

// ErrNotFound: the user has no session with that ID. It ended, or it is
// someone else's.
var ErrNotFound = apperr.NotFound("session.not_found", "session not found")
