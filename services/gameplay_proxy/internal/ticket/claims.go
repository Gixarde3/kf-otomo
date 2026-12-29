// The join-ticket payload.
//
// Copied from services/allocator/internal/token/claims.go. The two copies must stay in
// step: the Allocator signs these claims and the proxy verifies them, and an internal
// package of another module cannot be imported, so the contract is duplicated here with
// this note rather than shared through a module.

package ticket

import "github.com/golang-jwt/jwt/v5"

// The claim roles (design 31 §2). A claim without a role is a client claim: every ticket
// minted before peer-hosted matches existed is one, and a dedicated server never sees
// anything else.
const (
	RoleClient = "client"
	RoleHost   = "host"
)

// Claims is the payload of a join ticket, fixed by the launch hand-off contract
// (doc 14 §5). Embedding RegisteredClaims gives the standard validator and the standard
// field names — iss, sub, aud, exp, iat, jti — for free.
//
// Alloc and Srv tie the ticket to one allocation on one game server, so the proxy and
// the game server can refuse a ticket minted for a different match without consulting
// the allocator.
//
// Role, Cnf and Region are design 31's additions (docs/p2p-wire-contract.md §3.3). Role
// is "host" only on the claim that opens a peer-hosted room's host leg, and such a claim
// always carries Cnf.JKT, the RFC 7638 thumbprint of the Ed25519 key the host must prove
// it holds. Region is the Allocator's region; the proxy refuses a claim from another
// region. All three are omitted when empty, so a client claim is byte-for-byte the shape
// an older verifier already accepts.
//
// Proxy (prx) is the registered Gameplay Proxy the ticket may be presented at
// (design/39 §3.4). A proxy with an id refuses a ticket naming another, which is what
// makes one proxy's in-memory replay guard enough: a ticket is valid at one proxy only.
// It is omitted for a placement made without the proxy registry; a game server and a
// peer host ignore it.
type Claims struct {
	jwt.RegisteredClaims
	Alloc  string        `json:"alloc"`
	Srv    string        `json:"srv"`
	Role   string        `json:"role,omitempty"`
	Cnf    *Confirmation `json:"cnf,omitempty"`
	Region string        `json:"region,omitempty"`
	Proxy  string        `json:"prx,omitempty"`
}

// Confirmation is the RFC 7800 "cnf" member: the key a host claim is bound to.
type Confirmation struct {
	JKT string `json:"jkt"`
}

// IsHost reports whether the claim opens a host leg.
func (c *Claims) IsHost() bool { return c != nil && c.Role == RoleHost }

// HostJKT returns the host key thumbprint, or "" for a claim that is not bound to one.
func (c *Claims) HostJKT() string {
	if c == nil || c.Cnf == nil {
		return ""
	}
	return c.Cnf.JKT
}
