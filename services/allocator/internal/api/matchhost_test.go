package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
)

func getMatchHost(store MatchStore, rooms RoomStore, matchID string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	for _, rt := range matchHostRoute(store, rooms, nil) {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/matches/"+matchID+"/host", nil))
	return rec
}

// The host lookup names the host in lowercase and says whether the match is still live. An
// ended match is answered too: a replay is uploaded after the match.
func TestMatchHostAnswersForLiveAndEndedMatches(t *testing.T) {
	store, rooms, _, _ := rosterFixture(t)
	rec := getMatchHost(store, rooms, rosterMatch)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var got matchHostResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.HostPlayerID != rosterHost || got.Transport != "p2p_host" || got.Status != "active" || got.Room != "room-7" {
		t.Errorf("answer = %+v", got)
	}

	store.allocation = func(context.Context, string) (pool.AllocationInfo, error) {
		return pool.AllocationInfo{AllocationID: "alloc-1", ServerID: "room-7", Status: "ended"}, nil
	}
	if rec := getMatchHost(store, rooms, rosterMatch); rec.Code != http.StatusOK {
		t.Errorf("ended match: status = %d", rec.Code)
	}
}

func TestMatchHostRefusals(t *testing.T) {
	store, rooms, _, _ := rosterFixture(t)
	if rec := getMatchHost(store, rooms, "not-a-uuid"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad id: status = %d", rec.Code)
	}
	if rec := getMatchHost(store, rooms, "018f4a3e-1c2d-7abc-8def-00000000ffff"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown match: status = %d", rec.Code)
	}
	rooms.hostOf = func(context.Context, string) (string, string, error) { return "otomo-udp", "", nil }
	if rec := getMatchHost(store, rooms, rosterMatch); rec.Code != http.StatusConflict {
		t.Errorf("dedicated match: status = %d", rec.Code)
	}
	rooms.hostOf = func(context.Context, string) (string, string, error) { return "p2p_host", "", nil }
	if rec := getMatchHost(store, rooms, rosterMatch); rec.Code != http.StatusConflict {
		t.Errorf("no host yet: status = %d", rec.Code)
	}
}

// The route is Patch's alone.
func TestMatchHostRouteAdmitsOnlyPatch(t *testing.T) {
	store, rooms, _, _ := rosterFixture(t)
	routes := matchHostRoute(store, rooms, nil)
	if len(routes) != 1 || routes[0].Role != servicekey.RolePatch {
		t.Fatalf("routes = %+v, want one for the patch role", routes)
	}
	if got := matchHostRoute(store, nil, nil); got != nil {
		t.Error("the route is mounted without rooms")
	}
}
