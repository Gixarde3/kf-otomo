package authn

import (
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"gateway/gateway/internal/router"
)

// 01-auth §5.1 and §12.2: Auth now adds sid and backdates nbf by 5 s, and a later
// release may add more claims. The gateway ignores a claim it does not know and still
// checks signature, iss, aud and exp, so an additive claim can never lock a player out.
func TestAPlayerTokenWithAnUnknownClaimIsAccepted(t *testing.T) {
	keys := newTestJWKS(t, "player-key-1")
	reg := testRegistry(t, map[router.Group]string{router.GroupPlayer: keys.url()})
	mw := RequireGroup(reg, standardIssuers(router.GroupPlayer), 30*time.Second)

	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss":           playerIssuer,
		"aud":           []string{playerAudience},
		"sub":           "3f1a2b4c-5d6e-4f70-8192-a3b4c5d6e7f8",
		"sid":           "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d",
		"iat":           now.Unix(),
		"nbf":           now.Add(-5 * time.Second).Unix(),
		"exp":           now.Add(15 * time.Minute).Unix(),
		"x_later_claim": map[string]any{"anything": []int{1, 2}},
	})
	tok.Header["kid"] = keys.kid
	signed, err := tok.SignedString(keys.priv)
	if err != nil {
		t.Fatal(err)
	}

	if w := serve(t, mw, playerRoute, bearer(signed)); w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
}
