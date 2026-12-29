package api

import (
	"net/http"
	"slices"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

// TestEveryHandlerHasARoute is TestEveryRouteHasAHandler the other way round: a handler whose
// pattern is not in Routes() is never registered by the server, so it is dead code that looks
// served, and a route listed twice would be refused at start-up.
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

// TestRouteRolesAreKnownAndExplicit: every role a route names is one servicekey.Roles holds (a
// role outside it cannot be configured, so the route would refuse everyone), every internal route
// names its roles rather than inheriting "all of them", and a player route names none, because the
// server ignores Roles there and a list on it would be a check that never runs.
func TestRouteRolesAreKnownAndExplicit(t *testing.T) {
	for _, rt := range Routes() {
		switch rt.Group {
		case GroupInternal:
			if len(rt.Roles) == 0 {
				t.Errorf("%s admits every internal role by default; name its roles so a new role cannot widen it", rt.Pattern())
			}
			for _, role := range rt.Roles {
				if !slices.Contains(servicekey.Roles, role) {
					t.Errorf("%s names role %q, which servicekey.Roles does not hold", rt.Pattern(), role)
				}
			}
		case GroupPlayer:
			if len(rt.Roles) != 0 {
				t.Errorf("%s is a player route with service-key roles %v, which the server never checks", rt.Pattern(), rt.Roles)
			}
		}
	}
}

// TestNoRoleBothClaimsAndIsPaid is T1 stated over the route table: no role that may write a match
// claim may also call a route that pays. If one could, it could invent a match and collect for it.
func TestNoRoleBothClaimsAndIsPaid(t *testing.T) {
	byPattern := map[string]Route{}
	for _, rt := range Routes() {
		byPattern[rt.Pattern()] = rt
	}
	claim, ok := byPattern[http.MethodPost+" "+InternalPrefix+"/matches"]
	if !ok {
		t.Fatal("no claim route")
	}
	for _, payout := range []string{"/grants", "/loot"} {
		rt, ok := byPattern[http.MethodPost+" "+InternalPrefix+payout]
		if !ok {
			t.Fatalf("no %s route", payout)
		}
		for _, role := range claim.Roles {
			if slices.Contains(rt.Roles, role) || len(rt.Roles) == 0 {
				t.Errorf("role %q may write match claims and call %s", role, rt.Pattern())
			}
		}
		if !slices.Contains(rt.Roles, servicekey.RoleGameServer) {
			t.Errorf("%s does not admit the game server, which is the caller it exists for", rt.Pattern())
		}
	}
}
