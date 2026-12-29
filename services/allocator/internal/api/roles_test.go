package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// routeAllocationID is a valid UUID for a path placeholder, so a route that validates the
// id answers 400/404 rather than the 401/403 a missing key would produce.
const routeAllocationID = "0b7e0000-0000-4000-8000-000000000001"

// roleMatrixDeps is a route table whose stores answer "nothing", so every handler gets
// past its role check and the test sees the authorization answer rather than a store
// failure. A nil Log is what main passes in tests too.
func roleMatrixDeps() RouteDeps {
	return RouteDeps{
		Servers:     &fakeStore{},
		Allocations: &fakeAllocationStore{},
		Matches:     &fakeMatchStore{},
		Issuer:      &fakeIssuer{},
		Transports: transport.NewRegistry(testRegion,
			transport.NewUDP("play.example.com", 27000),
			transport.NewPhoton(),
		),
		Metrics:  metrics.New(prometheus.NewRegistry(), nil),
		Rooms:    &fakeRoomStore{},
		Subjects: fakeSubjectStore{},
		Proxies:  &fakeProxyStore{},
	}
}

// methodAndPath splits a Route pattern into the method and the path a request needs.
func methodAndPath(pattern string) (method, path string) {
	method, path, _ = strings.Cut(pattern, " ")
	path = strings.ReplaceAll(path, "{server_id}", "gs-alpha")
	path = strings.ReplaceAll(path, "{allocation_id}", routeAllocationID)
	path = strings.ReplaceAll(path, "{match_id}", matchID)
	path = strings.ReplaceAll(path, "{room_id}", testRoomID)
	path = strings.ReplaceAll(path, "{player_id}", routeAllocationID)
	return method, path
}

// TestRoutesDeclareARoleForEveryPath checks the table itself: every route names a role
// this build knows, no two routes claim one pattern, and no handler is missing.
func TestRoutesDeclareARoleForEveryPath(t *testing.T) {
	routes := InternalRoutes(roleMatrixDeps())
	if len(routes) == 0 {
		t.Fatal("InternalRoutes returned no routes")
	}

	known := make(map[servicekey.Role]bool, len(servicekey.Roles))
	for _, role := range servicekey.Roles {
		known[role] = true
	}

	seen := make(map[string]bool, len(routes))
	for _, route := range routes {
		if !known[route.Role] {
			t.Errorf("route %q declares role %q, which is not in servicekey.Roles", route.Pattern, route.Role)
		}
		if route.Handler == nil {
			t.Errorf("route %q has no handler", route.Pattern)
		}
		if seen[route.Pattern] {
			t.Errorf("route %q is mounted twice", route.Pattern)
		}
		seen[route.Pattern] = true
	}

	// A role with no route at all would be a key nobody can use, so the table must use
	// every role it names.
	used := make(map[servicekey.Role]bool, len(servicekey.Roles))
	for _, route := range routes {
		used[route.Role] = true
	}
	for _, role := range servicekey.Roles {
		if !used[role] {
			t.Errorf("role %q has no route", role)
		}
	}
}

// TestRoleMatrix is the full role × route matrix: every route admits exactly the role it
// declares and refuses every other role, in both directions at once. A role that may
// reserve a match therefore cannot register a server, and a game server cannot reserve
// one — not because a test says so, but because the table it enumerates says so.
func TestRoleMatrix(t *testing.T) {
	h := newMatchHarness(t, &fakeMatchStore{})
	routes := InternalRoutes(roleMatrixDeps())

	for _, route := range routes {
		method, path := methodAndPath(route.Pattern)
		t.Run(route.Pattern, func(t *testing.T) {
			// No key at all: the caller has not identified itself.
			req := httptest.NewRequest(method, path, strings.NewReader("{}"))
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("anonymous status = %d, want 401", rec.Code)
			}

			for _, role := range servicekey.Roles {
				status, body := h.do(t, method, path, role, "{}")
				if role == route.Role {
					if status == http.StatusUnauthorized || status == http.StatusForbidden {
						t.Errorf("role %q got %d on its own route: %s", role, status, body)
					}
					continue
				}
				if status != http.StatusForbidden {
					t.Errorf("role %q got %d on a route for %q, want 403: %s", role, status, route.Role, body)
				}
			}
		})
	}
}

// TestRoleSplitInBothDirections names the two crossings the ticket cares about, so a
// regression reports itself in the words of the rule rather than as a matrix row.
func TestRoleSplitInBothDirections(t *testing.T) {
	h := newMatchHarness(t, &fakeMatchStore{reserve: func(context.Context, pool.MatchReservation) (pool.Allocation, bool, error) {
		return pool.Allocation{AllocationID: routeAllocationID, ServerID: "gs-alpha", Status: "reserved"}, true, nil
	}})

	if status, body := h.do(t, http.MethodPost, "/internal/servers/register", servicekey.RoleMatchmaker, "{}"); status != http.StatusForbidden {
		t.Errorf("matchmaker on register = %d, want 403 (%s)", status, body)
	}
	if status, body := h.do(t, http.MethodPost, matchesPath, servicekey.RoleGameServer, matchReserveBody); status != http.StatusForbidden {
		t.Errorf("game server on reserve = %d, want 403 (%s)", status, body)
	}
	if status, body := h.do(t, http.MethodPost, matchesPath, servicekey.RoleSession, matchReserveBody); status != http.StatusForbidden {
		t.Errorf("session on match reserve = %d, want 403 (%s)", status, body)
	}
	if status, body := h.do(t, http.MethodDelete, "/internal/allocations/"+routeAllocationID, servicekey.RoleSession, ""); status != http.StatusForbidden {
		t.Errorf("session on release = %d, want 403 (%s)", status, body)
	}

	// And each caller still reaches its own surface, so the refusals above are a split
	// and not a blanket denial.
	if status, body := h.do(t, http.MethodPost, "/internal/servers/register", servicekey.RoleGameServer, `{"server_id":"gs-alpha","internal_addr":"10.0.0.1:27015","capacity":8}`); status != http.StatusNoContent {
		t.Errorf("game server on register = %d, want 204 (%s)", status, body)
	}
	if status, body := h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker, matchReserveBody); status != http.StatusCreated {
		t.Errorf("matchmaker on reserve = %d, want 201 (%s)", status, body)
	}
}
