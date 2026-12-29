// Package authn validates access tokens against one JWKS source per
// authentication domain.
//
// Verification is local and always against cached public keys: Gateway never
// calls Auth to ask whether a token is still valid (06-auth-identity-contract.md
// §1). The trade-off that buys is documented in that document's §6 — a revoked
// session stays usable until its access token expires.
package authn

import (
	"context"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// Claims is the token payload both domains emit, per
// 06-auth-identity-contract.md §9.1.
//
// RegisteredClaims carries iss, sub, aud, exp, nbf and iat; aud parses either
// the array form (which both emitters are pinned to produce) or a bare string,
// so nothing downstream has to special-case it.
type Claims struct {
	jwt.RegisteredClaims
	// Roles is present on staff tokens only. Player tokens carry no roles claim
	// at all (contract §4), which is why the player route table's MinRole is 0
	// throughout.
	Roles []string `json:"roles,omitempty"`
	// CLI and Agent mark an agent hand-off token minted by admin-auth (POST
	// /api/admin/auth/cli-tokens). Such a token is verified and role-checked like any
	// staff token; gateway_dev then re-checks it for liveness (its authn/clicheck.go).
	CLI   bool   `json:"cli,omitempty"`
	Agent string `json:"agent,omitempty"`
	// SA and Scp are set on a token exchanged from a service-account secret (POST
	// /admin-auth/service-token): SA is the account id and Scp the scope the admin edge
	// enforces (gateway_dev authn/scope.go). Other services ignore them.
	SA  string `json:"sa,omitempty"`
	Scp *Scope `json:"scp,omitempty"`
	// Name is the staff member's display name, which admin-auth puts on every staff token.
	Name string `json:"name,omitempty"`
	// JR and Fed are console federation's (design/48). JR is the bearer's role in each other
	// jurisdiction this console federates; the federation relay reads it and nothing else does. Fed
	// marks a token admin-auth minted for one request a console relayed in: RefuseFederated keeps
	// such a token off every route of the public listener.
	JR  map[string]string `json:"jr,omitempty"`
	Fed string            `json:"fed,omitempty"`
}

// Scope is the `scp` claim: the channels, namespaces and propose-only flag of a service
// account. Ch lists the release channels it may touch; Ns, when non-empty, the config
// namespaces (globs); Po is propose-only.
type Scope struct {
	Ns []string `json:"ns,omitempty"`
	Ch []string `json:"ch"`
	Po bool     `json:"po,omitempty"`
}

// roleRank is the staff role hierarchy from the identity contract §5:
// viewer < live_ops < admin. It is ordinal, not a permission bitmask — a token
// carrying several roles is judged by the highest one it holds.
var roleRank = map[string]int{
	"viewer":   1,
	"live_ops": 2,
	"admin":    3,
}

// HasRoleAtLeast reports whether any role on the token meets or exceeds min.
//
// A MinRole of 0 means "any valid token in the group is enough" and is true for
// every token, including one with no roles at all — that is the player domain's
// case, and it is deliberately not a special branch.
func (c *Claims) HasRoleAtLeast(min router.Role) bool {
	best := 0
	for _, r := range c.Roles {
		if rank := roleRank[r]; rank > best {
			best = rank
		}
	}
	return best >= int(min)
}

// EffectiveRole is the highest staff role the token holds, or 0 when it holds
// none. HasRoleAtLeast answers "may this token pass this bar"; this answers
// "which bar did it prove", which is what a route that must state the caller's
// role to an upstream needs. A token carrying several roles resolves to the
// highest, the same rule HasRoleAtLeast applies.
func (c *Claims) EffectiveRole() router.Role {
	best := 0
	for _, r := range c.Roles {
		if rank := roleRank[r]; rank > best {
			best = rank
		}
	}
	// roleRank's values are router.Role's, by construction (viewer 1, live_ops 2,
	// admin 3), so the rank is already the role.
	return router.Role(best)
}

type claimsKey struct{}

// WithClaims stores the verified claims on the request context, so a downstream
// handler — or an upstream reached through the proxy — never has to re-parse the
// token. Session keys its whole data model on `sub` (contract §4), and this is
// where that value becomes available without a second verification.
func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, claimsKey{}, c)
}

// ClaimsFrom returns the verified claims stored by the middleware, or nil when
// the request did not pass through it (a public route).
func ClaimsFrom(ctx context.Context) *Claims {
	c, _ := ctx.Value(claimsKey{}).(*Claims)
	return c
}
