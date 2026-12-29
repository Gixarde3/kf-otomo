package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/session/internal/api"
	"github.com/otomo-live/otomo/services/session/internal/servicekey"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// stubExts answers the ext route without Postgres, so a test can check which caller reaches
// which listener rather than what the store does (internal/store/ext_test.go owns that).
type stubExts struct{}

func (stubExts) WriteExt(_ context.Context, in store.ExtWrite) (store.ExtResult, error) {
	return store.ExtResult{Ext: in.Ext, Applied: true}, nil
}

// testExtWriteBody is what the Matchmaker sends for one player after one match.
func testExtWriteBody() string {
	return `{"player_id":"` + testPartyID + `","key":"` + testAllocID + `","ext":{}}`
}

// TestExtWriterKeyIsNotAPlayerToken is the ext pair of the two-plane boundary, in both
// directions: the platform's key does not open a player route (it is not a player token, so
// the public listener answers 401), and a player token does not open the internal listener
// (no configured service key matches, so it answers 401 before any route runs). The routes
// themselves are in api's table and in internalRoutes, so the generic matrices there cover
// the rest.
//
// The empty ext is deliberate: `{}` is what every document must accept, so the 200 below is
// about the key reaching the route and not about a published schema this test does not have.
func TestExtWriterKeyIsNotAPlayerToken(t *testing.T) {
	keys, texts := internalKeys(t)
	matchmakerKey := texts[servicekey.RoleMatchmaker]
	h := newHarness(t, func(d *Deps) {
		d.CallbackKeys = keys
		d.Handlers = &api.Handlers{Exts: stubExts{}}
	})
	internal := "http://" + h.InternalAddr().String()

	// The writer's key on the player's own read: refused as a token.
	if got := call(t, h, http.MethodGet, h.publicURL+"/api/player/session/me", matchmakerKey, ""); got != http.StatusUnauthorized {
		t.Errorf("the matchmaker's key on GET /api/player/session/me = %d, want 401: a service key is not a player token", got)
	}

	// A player's token on the writer: refused as a key.
	if got := call(t, h, http.MethodPost, internal+"/internal/session/players/ext", h.playerToken(t), testExtWriteBody()); got != http.StatusUnauthorized {
		t.Errorf("a player token on the ext write = %d, want 401", got)
	}

	// And the writer's own key does reach it, so the 401s above are about the key and not
	// about the route being absent.
	if got := call(t, h, http.MethodPost, internal+"/internal/session/players/ext", matchmakerKey, testExtWriteBody()); got != http.StatusOK {
		t.Errorf("the matchmaker's key on its own ext write = %d, want 200", got)
	}
}

// TestTheExtRouteIsNotOnThePublicListener states the plane boundary from the route tables
// instead of by trying a request: the path exists in internalRoutes and nowhere in
// api.Routes, so no gateway can reach it however it is configured.
func TestTheExtRouteIsNotOnThePublicListener(t *testing.T) {
	var internal bool
	for _, rt := range internalRoutes() {
		if rt.Pattern == api.ExtWritePattern {
			internal = true
		}
	}
	if !internal {
		t.Fatalf("%s is not in internalRoutes", api.ExtWritePattern)
	}
	for _, rt := range api.Routes() {
		if rt.Path == "/internal/session/players/ext" {
			t.Fatalf("%s is in api.Routes, which the gateway forwards: a player-plane path cannot be the writer", rt.Pattern())
		}
	}
}
