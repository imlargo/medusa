package identity

import "github.com/imlargo/medusa/apperr"

var (
	// ErrNotFound: no user has this account of the provider linked.
	ErrNotFound = apperr.NotFound("identity.not_found", "this provider account is not linked to a user")

	// ErrLinked: the account of the provider already signs in to a user.
	ErrLinked = apperr.Conflict("identity.linked", "this provider account is already linked to a user")

	// ErrProviderLinked: the user already has an account of this provider
	// linked.
	ErrProviderLinked = apperr.Conflict("identity.provider_linked", "an account of this provider is already linked to the user")
)
