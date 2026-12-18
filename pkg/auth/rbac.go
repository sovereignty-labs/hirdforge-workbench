package auth

import (
	"fmt"
	"strings"
)

// Role is the RBAC role enum. The zero value ("") is not a role: an unknown
// or empty role is default-deny everywhere in this package.
type Role string

const (
	RoleOwner  Role = "owner"
	RoleAdmin  Role = "admin"
	RoleMember Role = "member"
	RoleViewer Role = "viewer"
)

// Valid reports whether the role is one of the four known roles.
func (r Role) Valid() bool {
	switch r {
	case RoleOwner, RoleAdmin, RoleMember, RoleViewer:
		return true
	default:
		return false
	}
}

// String satisfies fmt.Stringer without exposing an unknown role as anything.
func (r Role) String() string { return string(r) }

// The permission matrix. Default-deny: only the named role in each method's
// switch gets the permission; anything else (including "") denies.
//
//	                      owner  admin  member  viewer
//	CanManageUsers          x      x      -       -
//	CanManageServerConfig   x      x      -       -
//	CanRunAgents            x      x      x       -
//	CanReadProject          x      x      x       x
//	CanWriteProject         x      x      x       -
//	CanApprovePolicy        x      x      -       -
func (r Role) CanManageUsers() bool {
	return r == RoleOwner || r == RoleAdmin
}

func (r Role) CanManageServerConfig() bool {
	return r == RoleOwner || r == RoleAdmin
}

func (r Role) CanRunAgents() bool {
	return r == RoleOwner || r == RoleAdmin || r == RoleMember
}

func (r Role) CanReadProject() bool {
	return r == RoleOwner || r == RoleAdmin || r == RoleMember || r == RoleViewer
}

func (r Role) CanWriteProject() bool {
	return r == RoleOwner || r == RoleAdmin || r == RoleMember
}

func (r Role) CanApprovePolicy() bool {
	return r == RoleOwner || r == RoleAdmin
}

// ParseRole validates a wire-persisted role string, rejecting anything that
// is not one of the four known roles (default-deny on unknown roles).
func ParseRole(s string) (Role, error) {
	r := Role(strings.ToLower(strings.TrimSpace(s)))
	if !r.Valid() {
		return "", fmt.Errorf("unknown role %q", s)
	}
	return r, nil
}
