// Package auth verifies the staff tokens this service is called with.
//
// The tokens are issued by PHP Admin Auth and verified here against its JWKS, an
// independent second check behind Gateway's (COM-4, and 00-common-stack.md §1a):
// a private network keeps outsiders out, but every service still re-verifies the
// issuer and audience itself rather than trusting "this came from inside the
// network" as authorization. Rejecting a token is therefore the normal outcome of
// being called directly, and only the second line of defence.
package auth

import (
	"context"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// Role is a staff permission level, ordered so that a comparison is the whole of
// the hierarchy check: viewer < live_ops < admin (06-auth-identity-contract.md §5).
type Role int

const (
	RoleViewer  Role = iota + 1
	RoleLiveOps      // may change things on dev and staging
	RoleAdmin        // may change things on live, and roll back
)

// String returns the role's claim spelling, which is also the name it appears under
// in an error message or a log line.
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

// ParseRole maps a `roles` claim element onto a Role. The second result is false for
// a name this service does not know, which callers must treat as "grants nothing"
// rather than as an error: a token may legitimately carry a role minted for a later
// version of the hierarchy, and refusing the whole token for it would lock that
// staff member out of everything instead of just the routes that role would have
// granted.
func ParseRole(name string) (Role, bool) {
	switch name {
	case "viewer":
		return RoleViewer, true
	case "live_ops":
		return RoleLiveOps, true
	case "admin":
		return RoleAdmin, true
	default:
		return 0, false
	}
}

// Claims is the verified staff token, as 06-auth-identity-contract.md §5 defines it.
//
// `sub` is admin-auth's own staff account id, the stable handle every downstream decision —
// the audit log's actor_id, for instance — hangs off. `name` is optional and, when
// present, carries a denormalized human-readable name; when it is absent the audit
// trail falls back to `sub`, which is what ActorName centralizes.
type Claims struct {
	jwt.RegisteredClaims
	Roles []string `json:"roles,omitempty"`
	Name  string   `json:"name,omitempty"`

	// CLI, Agent, SA and Scp mark an agent token minted by admin-auth. SA is set only on
	// a token exchanged from a service-account secret, and Scp is the part of that
	// account's scopes enforced here (channels, namespaces, propose_only). `sub` stays
	// the accountable staff member. They are additive: a token without them is a staff
	// token and is treated exactly as before.
	CLI   bool        `json:"cli,omitempty"`
	Agent string      `json:"agent,omitempty"`
	SA    string      `json:"sa,omitempty"`
	Scp   *AgentScope `json:"scp,omitempty"`
}

// AgentScope is the `scp` claim of a service-account token.
type AgentScope struct {
	Namespaces  []string `json:"ns,omitempty"`
	Channels    []string `json:"ch"`
	ProposeOnly bool     `json:"po,omitempty"`
}

// IsServiceAccount reports whether a service-account token is calling.
func (c *Claims) IsServiceAccount() bool { return c.SA != "" }

// ScopeDenial returns "" when a service-account token may touch channel (and, when
// given, every namespace), and a short reason otherwise. A staff token, or an agent
// token that is not a service account, is never denied here: its limits are its role.
// A service-account token without an scp claim is denied everything, so a token
// issued by a future version that drops the claim fails closed.
func (c *Claims) ScopeDenial(channel string, namespaces ...string) string {
	if !c.IsServiceAccount() {
		return ""
	}
	if c.Scp == nil {
		return "the token carries no scope"
	}
	if channel != "" && !contains(c.Scp.Channels, channel) {
		return "this service account may not use channel " + channel
	}
	for _, ns := range namespaces {
		if len(c.Scp.Namespaces) > 0 && !matchAny(c.Scp.Namespaces, ns) {
			return "this service account may not touch namespace " + ns
		}
	}
	return ""
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// matchAny reports whether name matches a glob in patterns, where * is any run of
// characters.
func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if globMatch(p, name) {
			return true
		}
	}
	return false
}

func globMatch(pattern, name string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}
	if !strings.HasPrefix(name, parts[0]) {
		return false
	}
	name = name[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(name, mid)
		if i < 0 {
			return false
		}
		name = name[i+len(mid):]
	}
	return strings.HasSuffix(name, last) && len(name) >= len(last)
}

// ActorName returns the name to denormalize into an audit row: the token's `name`
// claim when it carries one, and the subject otherwise. The subject is always the
// fallback rather than an empty string, because a row that says "someone did this" is
// not an audit trail.
func (c *Claims) ActorName() string {
	if c.Name != "" {
		return c.Name
	}
	return c.Subject
}

// HasRoleAtLeast reports whether the token carries a role at or above min. A token
// carrying several roles is judged by the highest one present; a token carrying none
// the service recognises fails every min above zero.
func (c *Claims) HasRoleAtLeast(min Role) bool {
	best := Role(0)
	for _, name := range c.Roles {
		if r, ok := ParseRole(name); ok && r > best {
			best = r
		}
	}
	return best >= min
}

// claimsKey is the context key verified claims are stored under. It is an
// unexported struct type, so no importing package can collide with it.
type claimsKey struct{}

// WithClaims returns a copy of ctx carrying c. The server calls this once a request's
// token has been verified, so a handler below can read who is calling without
// re-parsing the Authorization header.
func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, claimsKey{}, c)
}

// ClaimsFrom returns the verified claims stored by WithClaims, or nil when the
// request carries none — which can only happen on a route the auth middleware did not
// guard, and is a bug in the route table rather than a client error.
func ClaimsFrom(ctx context.Context) *Claims {
	c, _ := ctx.Value(claimsKey{}).(*Claims)
	return c
}
