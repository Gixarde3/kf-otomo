package auth

import (
	"context"

	"uuid"
)

// Role is a staff permission level, ordered so that a comparison is the whole of the hierarchy
// check: viewer < live_ops < admin (06-auth-identity-contract.md §5).
//
// Telemetry has staff routes at two levels today: a viewer reads crash groups and rollups, and a
// live_ops member triages them (resolve, ignore, reopen). Admin is the level above that, unused here
// today and kept so the ladder matches every other service rather than inventing a shorter one.
type Role int

const (
	RoleNone    Role = iota // no role at all; what a route with no minimum asks for
	RoleViewer              // read-only staff access
	RoleLiveOps             // may change things on dev and staging
	RoleAdmin               // may change things on live, and roll back
)

// String returns the role's claim spelling, which is also the name it appears under in an error
// message or a log line.
func (r Role) String() string {
	switch r {
	case RoleViewer:
		return "viewer"
	case RoleLiveOps:
		return "live_ops"
	case RoleAdmin:
		return "admin"
	default:
		return "none"
	}
}

// ParseRole maps a `roles` claim element onto a Role. The second result is false for a name this
// service does not know, which callers must treat as "grants nothing" rather than as an error: a
// token may legitimately carry a role minted for a later version of the hierarchy, and refusing
// the whole token for it would lock that staff member out of everything.
func ParseRole(name string) (Role, bool) {
	switch name {
	case "viewer":
		return RoleViewer, true
	case "live_ops":
		return RoleLiveOps, true
	case "admin":
		return RoleAdmin, true
	default:
		return RoleNone, false
	}
}

// Identity is a verified token after the checks both domains share: signature, issuer, audience,
// expiry, and a usable subject.
//
// One type covers both domains because everything downstream needs the same two things — who is
// calling, and what they may do — and the difference between the domains is a property of the
// Verifier that produced the Identity, not of the result. Subject is the player UUID on a player
// token and uuid.Nil on a staff token; Roles is empty on a player token by construction.
type Identity struct {
	Subject uuid.UUID // a player UUID; uuid.Nil for a staff token
	Roles   []string  // staff only; always nil for a player token
	Name    string    // staff only: the `name` claim admin-auth adds; may be empty
	// Actor is the staff account id (admin-auth's `sub`). It is kept separately because Subject is
	// a player UUID: dropping the staff subject left every staff audit row unable to name who made
	// the change, which is the one thing such a row is for.
	Actor string
	// ServiceAccount is the `sa` claim of a staff token exchanged from a service-account secret;
	// "" for a person's token. The staff guard refuses any token that has one.
	ServiceAccount string
}

// ActorName is the name an audit row records for this identity: the `name` claim when the token
// carries one, and the subject otherwise. A row that says "someone did this" is not an audit
// trail — the same rule Config and Session follow.
func (i *Identity) ActorName() string {
	if i.Name != "" {
		return i.Name
	}
	if i.Actor != "" {
		return i.Actor
	}
	if i.Subject != uuid.Nil() {
		return i.Subject.String()
	}
	return ""
}

// HasRoleAtLeast reports whether the identity carries a role at or above min. An identity carrying
// several roles is judged by the highest one present; one carrying no role this service recognises
// fails every min above RoleNone.
func (i *Identity) HasRoleAtLeast(min Role) bool {
	if i == nil {
		return false
	}
	best := RoleNone
	for _, name := range i.Roles {
		if r, ok := ParseRole(name); ok && r > best {
			best = r
		}
	}
	return best >= min
}

// claimsKey is the context key a verified Identity is stored under. It is an unexported struct
// type, so no importing package can collide with it.
type claimsKey struct{}

// WithIdentity returns a copy of ctx carrying id. The server calls this once a request's token
// has been verified, so a handler below can read who is calling without re-parsing the
// Authorization header.
func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, claimsKey{}, id)
}

// IdentityFrom returns the verified identity stored by WithIdentity, or nil when the request
// carries none — which can only happen on a route whose guard was not applied, and is a bug in
// the route table rather than a client error.
func IdentityFrom(ctx context.Context) *Identity {
	id, _ := ctx.Value(claimsKey{}).(*Identity)
	return id
}
