package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// fakeClaims records what the handler asked the store to write.
type fakeClaims struct {
	got   []store.MatchClaim
	err   error
	calls int
}

func (f *fakeClaims) ObserveMatch(_ context.Context, c store.MatchClaim) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	f.got = append(f.got, c)
	return nil
}

func claimBody(match, source string, players ...string) string {
	out := `{"match_id":"` + match + `","source":"` + source + `","player_ids":[`
	for i, p := range players {
		if i > 0 {
			out += ","
		}
		out += `"` + p + `"`
	}
	return out + `]}`
}

func TestMatchesRecordsEveryPlayer(t *testing.T) {
	f := &fakeClaims{}
	other := "018f4a3e-1c2d-7abc-8def-0123456789ef"
	rec := serve(t, Matches(Deps{Claims: f}), claimBody(matchID.String(), "allocator", playerID.String(), other), nil)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body %s)", rec.Code, rec.Body.String())
	}
	if f.calls != 2 {
		t.Fatalf("ObserveMatch calls = %d, want 2", f.calls)
	}
	if f.got[0].MatchID != matchID {
		t.Errorf("match_id = %v, want %v", f.got[0].MatchID, matchID)
	}
	if f.got[0].Source != "allocator" {
		t.Errorf("source = %q, want allocator", f.got[0].Source)
	}
}

func TestMatchesCollapsesADuplicatePlayer(t *testing.T) {
	f := &fakeClaims{}
	rec := serve(t, Matches(Deps{Claims: f}), claimBody(matchID.String(), "allocator", playerID.String(), playerID.String()), nil)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if f.calls != 1 {
		t.Fatalf("ObserveMatch calls = %d, want 1: a repeated id is one row", f.calls)
	}
}

func TestMatchesRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		body string
		code string
	}{
		{"bad match id", claimBody("not-a-uuid", "allocator", playerID.String()), "invalid_match_id"},
		{"bad player id", claimBody(matchID.String(), "allocator", "nope"), "invalid_player_id"},
		{"no players", claimBody(matchID.String(), "allocator"), "no_players"},
		{"no source", claimBody(matchID.String(), "", playerID.String()), "missing_source"},
		{"bad ended_at", `{"match_id":"` + matchID.String() + `","source":"s","player_ids":["` + playerID.String() + `"],"ended_at":"yesterday"}`, "invalid_ended_at"},
		{"unknown field", `{"match_id":"` + matchID.String() + `","source":"s","player_ids":["` + playerID.String() + `"],"amount":500}`, "invalid_body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeClaims{}
			rec := serve(t, Matches(Deps{Claims: f}), tc.body, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
			}
			if f.calls != 0 {
				t.Fatalf("ObserveMatch called %d times on a refused request, want 0", f.calls)
			}
			if code := errorCode(t, rec); code != tc.code {
				t.Errorf("code = %q, want %q", code, tc.code)
			}
		})
	}
}

func TestMatchesRefusesWithoutAStore(t *testing.T) {
	rec := serve(t, Matches(Deps{}), claimBody(matchID.String(), "allocator", playerID.String()), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: a missing writer must not read as success", rec.Code)
	}
}

func TestMatchesReportsAStoreFailureWithoutLeakingIt(t *testing.T) {
	f := &fakeClaims{err: errors.New("connection refused to 10.0.0.5:5432")}
	rec := serve(t, Matches(Deps{Claims: f}), claimBody(matchID.String(), "allocator", playerID.String()), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if code := errorCode(t, rec); code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
}

// TestClaimRouteAdmitsOnlyTheMatchmaker is the T1 guarantee at the routing layer: the claim route
// names RoleMatchmaker, so a game-server key is refused before the handler runs. Without this, a
// game server could author the very fact that authorises its own payout.
func TestClaimRouteAdmitsOnlyTheMatchmaker(t *testing.T) {
	var route *Route
	routes := Routes()
	for i := range routes {
		if routes[i].Path == InternalPrefix+"/matches" {
			route = &routes[i]
			break
		}
	}
	if route == nil {
		t.Fatal("no /internal/economy/matches route registered")
	}
	if len(route.Roles) != 1 || route.Roles[0] != servicekey.RoleMatchmaker {
		t.Fatalf("route admits %v, want exactly [%s]", route.Roles, servicekey.RoleMatchmaker)
	}
	if route.Group != GroupInternal {
		t.Errorf("group = %v, want internal: a player token must not reach the claim route", route.Group)
	}
}

// TestClaimRouteHasAHandler keeps Routes() and Handlers() in step: the server treats a route with
// no handler as a start-up failure, and this catches it in a unit test first.
func TestClaimRouteHasAHandler(t *testing.T) {
	pattern := http.MethodPost + " " + InternalPrefix + "/matches"
	if _, ok := Handlers(Deps{})[pattern]; !ok {
		t.Fatalf("no handler registered for %q", pattern)
	}
}
