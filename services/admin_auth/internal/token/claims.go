// The access-token payload.

package token

import (
	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/admin_auth/internal/svcacct"
)

// Claims is the payload of a staff access token, fixed by the identity contract
// (06 §9.1). Embedding RegisteredClaims is what gives the standard validator and the
// standard field names — iss, sub, aud, exp, nbf, iat, jti — for free.
//
// Roles exists because Gateway parses staff and player tokens into one struct, and
// staff tokens always carry at least one. Name rides along for the audit rows written
// downstream; it is omitted when empty so a nameless token stays compact.
//
// CLI and Agent are set only on an agent hand-off token (POST
// /api/admin/auth/cli-tokens). They are additive: a verifier that does not know them
// still verifies the token with the same keys, issuer and audience, and still enforces
// the same roles claim, which is what keeps role enforcement identical to a browser
// token. The jti (RegisteredClaims.ID) names the cli_token row that makes the token
// revocable.
//
// SA and Scp are set only on a token issued by exchanging a service-account secret (POST
// /admin-auth/service-token). SA is the service account's id; Scp is the part of its
// scopes the edge enforces (channels, namespaces, propose_only). `sub` stays the owner's
// staff id, so every service's audit row still names an accountable person; SA is what
// lets a service say the actor was an agent. They are additive like CLI and Agent.
type Claims struct {
	jwt.RegisteredClaims
	Roles []string       `json:"roles"`
	Name  string         `json:"name,omitempty"`
	CLI   bool           `json:"cli,omitempty"`
	Agent string         `json:"agent,omitempty"`
	SA    string         `json:"sa,omitempty"`
	Scp   *svcacct.Claim `json:"scp,omitempty"`
	// JR and Fed are console federation's (design/48), additive like the others. JR is the
	// bearer's role in each other jurisdiction this console federates; a staff member with no such
	// role has no JR at all. Fed is set only on a token minted for a federated request: the
	// jurisdiction of the console the request came from. The edge refuses a Fed token on every
	// route of its public listener, so it is good only for the call it was minted for.
	JR  map[string]string `json:"jr,omitempty"`
	Fed string            `json:"fed,omitempty"`
}
