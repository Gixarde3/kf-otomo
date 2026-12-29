package api

import (
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
)

// TestEveryRouteHasAHandler and TestEveryHandlerHasARoute are the two directions of the binding:
// a route with no handler is a path the server refuses to start on, and a handler with no route is
// dead code that looks served.
func TestEveryRouteHasAHandler(t *testing.T) {
	handlers := Handlers(Deps{})
	for _, rt := range Routes() {
		if h, ok := handlers[rt.Pattern()]; !ok || h == nil {
			t.Errorf("route %q has no handler, so the server cannot start", rt.Pattern())
		}
	}
}

func TestEveryHandlerHasARoute(t *testing.T) {
	patterns := map[string]bool{}
	for _, rt := range Routes() {
		if patterns[rt.Pattern()] {
			t.Errorf("route %q is listed twice", rt.Pattern())
		}
		patterns[rt.Pattern()] = true
	}
	for pattern := range Handlers(Deps{}) {
		if !patterns[pattern] {
			t.Errorf("handler %q has no route, so the server never serves it", pattern)
		}
	}
}

// TestEveryRouteNamesItsRoles is the rule this table exists for: an internal route with no roles
// admits every role servicekey.Roles holds, so adding a role would silently widen it. Every route
// states its callers, and every role it states is one the service can actually load a key for.
func TestEveryRouteNamesItsRoles(t *testing.T) {
	for _, rt := range Routes() {
		if len(rt.Roles) == 0 {
			t.Errorf("%s admits every internal role by default; name its roles so a new role cannot widen it", rt.Pattern())
		}
		for _, role := range rt.Roles {
			if !contains(servicekey.Roles, role) {
				t.Errorf("%s names role %q, which servicekey.Roles does not hold", rt.Pattern(), role)
			}
		}
	}
}

// TestTheTwoSidesOfAMatchAreDifferentCallers is T1: the role that registers the roster is not the
// role whose end makes the claim due. If one role could do both, it could invent a match and then
// declare it over, and the claim would be its own word twice.
//
// The ended path admits both callers, because 03-matchmaker §7.5 puts the Allocator's outbox on
// it, so the route table alone no longer holds T1. The handler does: whatever body the Allocator
// sends there, its request never reaches the claim registry, and only a game server's does.
func TestTheTwoSidesOfAMatchAreDifferentCallers(t *testing.T) {
	byPattern := map[string]Route{}
	for _, rt := range Routes() {
		byPattern[rt.Pattern()] = rt
	}
	register, ok := byPattern[http.MethodPost+" "+InternalPrefix+"/matches"]
	if !ok {
		t.Fatal("no register route")
	}
	ended, ok := byPattern[http.MethodPost+" "+InternalPrefix+"/matches/{id}/ended"]
	if !ok {
		t.Fatal("no ended route")
	}
	if len(register.Roles) != 1 || register.Roles[0] != servicekey.RoleAllocator {
		t.Errorf("register admits %v, want the Allocator only", register.Roles)
	}
	if len(ended.Roles) != 2 || !contains(ended.Roles, servicekey.RoleAllocator) || !contains(ended.Roles, servicekey.RoleGameServer) {
		t.Errorf("ended admits %v, want the Allocator and a game server", ended.Roles)
	}

	path := InternalPrefix + "/matches/" + matchID + "/ended"
	for _, body := range []string{"", `{}`, `{"player_ids":["` + playerA + `"]}`, allocatorEndBody("ended")} {
		matches := &fakeStore{}
		srv := matchServerAs(t, Deps{Matches: matches, Placed: &fakePlaced{}, Returns: &fakeReturns{}}, servicekey.RoleAllocator)
		post(t, srv.URL+path, body)
		if matches.endCalls != 0 {
			t.Errorf("the Allocator's end with body %q reached the claim registry", body)
		}
	}
	matches := &fakeStore{}
	srv := matchServerAs(t, Deps{Matches: matches, Placed: &fakePlaced{}, Returns: &fakeReturns{}}, servicekey.RoleGameServer)
	post(t, srv.URL+path, "")
	if matches.endCalls != 1 {
		t.Errorf("a game server's end reached the claim registry %d times, want 1", matches.endCalls)
	}
}

// TestTheMatchPlayersRouteAdmitsOnlyChatAndPatch: the roster read exists for chat, so chat's role is the
// only one that may call it and no other role's key can read a match's players. The mirror half
// matters as much: chat may not register a match or end one, so a caller that holds a channel's
// audience cannot author or close the match that audience belongs to.
func TestTheMatchPlayersRouteAdmitsOnlyChatAndPatch(t *testing.T) {
	for _, rt := range Routes() {
		switch rt.Path {
		case InternalPrefix + "/matches/{id}/players":
			if len(rt.Roles) != 2 || !contains(rt.Roles, servicekey.RoleChat) || !contains(rt.Roles, servicekey.RolePatch) {
				t.Errorf("%s admits %v, want chat and patch only", rt.Pattern(), rt.Roles)
			}
		case InternalPrefix + "/matches", InternalPrefix + "/matches/{id}/ended":
			for _, role := range rt.Roles {
				if role == servicekey.RoleChat {
					t.Errorf("%s admits chat, which may only read a roster", rt.Pattern())
				}
			}
		}
	}
}

func contains[T comparable](xs []T, x T) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
