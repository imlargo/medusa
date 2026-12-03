// Package org holds the organizations of the app: the tenants its users
// work in. A user belongs to an organization through a membership, which
// gives them a role in it.
//
// A request acts in the organization its path names, and only once the
// caller's membership is read: Handler.Enter puts the organization in the
// caller's auth.Principal as its tenant, and what the role allows as its
// permissions.
package org

import (
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Role is what a member is in an organization.
type Role string

// The roles, from the one that may do everything down.
const (
	// RoleOwner may do everything, including deleting the organization and
	// making other owners. An organization always has one.
	RoleOwner Role = "owner"

	// RoleAdmin manages the organization and its members, except its
	// owners.
	RoleAdmin Role = "admin"

	// RoleMember works in the organization and manages nothing of it.
	RoleMember Role = "member"
)

// What a role allows on the organization itself, as permissions of the
// caller's principal for the request.
const (
	// PermissionWrite: change the organization.
	PermissionWrite = "organizations:write"

	// PermissionDelete: delete the organization.
	PermissionDelete = "organizations:delete"

	// PermissionWriteMembers: invite, change the role of a member, or
	// remove one.
	PermissionWriteMembers = "members:write"
)

// permissions is what each role may do. A feature with data of an
// organization adds its own permissions to the roles that have them.
var permissions = map[Role][]string{
	RoleOwner:  {PermissionWrite, PermissionWriteMembers, PermissionDelete},
	RoleAdmin:  {PermissionWrite, PermissionWriteMembers},
	RoleMember: {},
}

// rank orders the roles: a higher one may do what a lower one may. Zero is
// not a role.
func (r Role) rank() int {
	switch r {
	case RoleOwner:
		return 3
	case RoleAdmin:
		return 2
	case RoleMember:
		return 1
	}
	return 0
}

// Valid reports whether r is one of the roles.
func (r Role) Valid() bool {
	return r.rank() > 0
}

// Permissions are what a member with the role may do in its organization.
// Something that is not a role may do nothing.
func (r Role) Permissions() []string {
	return slices.Clone(permissions[r])
}

// mayChange reports whether a member with the role may turn a member who is
// from into to, or remove them (to is then from). Members are managed from
// admin up, and nobody gives or takes away a role above their own: only an
// owner makes an owner, or stops one from being it.
func (r Role) mayChange(from, to Role) bool {
	return to.Valid() && r.rank() >= RoleAdmin.rank() && from.rank() <= r.rank() && to.rank() <= r.rank()
}

// Organization is a tenant, as one of its members sees it.
type Organization struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// Role is what the caller is in it.
	Role Role `json:"role" enum:"owner,admin,member"`
}

// Member is a user in an organization.
type Member struct {
	UserID   int64     `json:"user_id"`
	Email    string    `json:"email"`
	Role     Role      `json:"role" enum:"owner,admin,member"`
	JoinedAt time.Time `json:"joined_at"`
}

// MaxNameLength is the longest name of an organization, in characters.
const MaxNameLength = 80

// NormalizeName is the name as it is stored: on one line, without the
// space around it, and with one space where it had several or a control
// character. A name goes into the subject of a mail. A name that is then
// empty is ErrNameRequired, and one longer than MaxNameLength is
// ErrNameTooLong.
func NormalizeName(name string) (string, error) {
	name = strings.Join(strings.FieldsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if name == "" {
		return "", ErrNameRequired
	}
	if utf8.RuneCountInString(name) > MaxNameLength {
		return "", ErrNameTooLong
	}
	return name, nil
}
