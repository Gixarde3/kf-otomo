package authn

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gateway/gateway/internal/router"
)

// A regional gateway (design/40-regions-and-topology.md §10) runs far from Auth. It verifies player
// tokens against a JWKS file, the one the region's fleet agent keeps from the control plane over the
// regional link, exactly as the core gateway verifies them against the file Auth exports. This proves
// the property that makes that work: with a file source, verification never touches the network, so
// it needs Auth neither per request nor at all, and keeps working while the issuer is unreachable.
func TestPlayerTokensVerifyOfflineFromAJWKSFile(t *testing.T) {
	auth := newTestJWKS(t, "player-k1")

	// What the fleet agent does: copy the issuer's key set into a file on the region host.
	res, err := http.Get(auth.url())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	copies := auth.fetchCount()
	// From here on the issuer is unreachable, as it is from a region whose link is down.
	auth.Close()

	reg := NewRegistryFromSources(map[router.Group]Source{router.GroupPlayer: {File: path}})
	reg.Start(t.Context())
	waitReady(t, reg, true)

	mw := RequireGroup(reg, standardIssuers(router.GroupPlayer), 30*time.Second)
	route := router.Route{Method: "GET", Pattern: "/api/player/session/me", Group: router.GroupPlayer}
	token := auth.sign(t, validPlayerClaims())
	for i := 0; i < 50; i++ {
		if w := serve(t, mw, route, bearer(token)); w.Code != http.StatusOK {
			t.Fatalf("request %d: %d %s", i, w.Code, w.Body)
		}
	}
	// A token from another key is still refused: offline does not mean lenient.
	other := newTestJWKS(t, "player-k1")
	assertRejected(t, serve(t, mw, route, bearer(other.sign(t, validPlayerClaims()))), http.StatusUnauthorized, "invalid_signature")
	if got := auth.fetchCount(); got != copies {
		t.Fatalf("the gateway fetched the issuer's key set %d times; a file source must never fetch", got-copies)
	}
}
