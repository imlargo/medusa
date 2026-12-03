package auth

import (
	"context"
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/imlargo/medusa"
	"github.com/imlargo/medusa/apperr"
)

// ErrPermissionDenied: the caller is known and its credentials are good,
// and what it is in the tenant does not allow this.
var ErrPermissionDenied = apperr.PermissionDenied("auth.permission_denied", "you are not allowed to do this here")

// Can reports whether the principal has permission: whether what it is in
// its tenant allows the action.
func (p Principal) Can(permission string) bool {
	return slices.Contains(p.Permissions, permission)
}

// Can reports whether the principal in ctx has permission. It is false
// when ctx carries no principal.
//
// Use it for an action that is part of a larger one, such as a field only
// some roles may set. A route that is closed to a role as a whole takes
// [RequirePermission], and a rule about one resource (only its author
// edits it) is a business rule of the service, with its own declared
// error.
func Can(ctx context.Context, permission string) bool {
	p, ok := PrincipalFrom(ctx)
	return ok && p.Can(permission)
}

// RequirePermission lets a request through only if its principal has
// every one of permissions. It answers 403 auth.permission_denied
// otherwise, and 401 when the route was reached without [Middleware].
//
// It runs after the [Enrich] that fills [Principal.Permissions], and next
// to [Require] on a route that asks for both: Require is about the
// credential, RequirePermission about the role. It panics without a
// permission: a guard that asks for nothing lets everyone through.
func RequirePermission(permissions ...string) gin.HandlerFunc {
	if len(permissions) == 0 {
		panic("auth: RequirePermission needs at least one permission")
	}

	return func(c *gin.Context) {
		principal, ok := PrincipalFrom(c.Request.Context())
		if !ok {
			medusa.AbortWithError(c, medusa.ErrMissingCredentials)
			return
		}

		for _, permission := range permissions {
			if !principal.Can(permission) {
				medusa.AbortWithError(c, ErrPermissionDenied.WithMeta("required_permission", permission))
				return
			}
		}
		c.Next()
	}
}
