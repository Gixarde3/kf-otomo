package server

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/session/internal/servicekey"
)

// concretePath fills a pattern's placeholders so a mux can match it.
func concretePath(pattern string) string {
	_, path, _ := strings.Cut(pattern, " ")
	path = strings.ReplaceAll(path, "{party_id}", testPartyID)
	path = strings.ReplaceAll(path, "{player_id}", testPartyID)
	return strings.ReplaceAll(path, "{allocation_id}", testAllocID)
}

// TestTheInternalRouteTableIsWellFormed catches at test time what would otherwise be a
// boot-time panic (a duplicate pattern makes ServeMux panic) or a row no request can ever
// reach. The role and the handler are what make a row safe: a route without a role would
// admit any configured key, and one without a handler would answer a nil call.
func TestTheInternalRouteTableIsWellFormed(t *testing.T) {
	seen := make(map[string]bool)
	for _, rt := range internalRoutes() {
		if seen[rt.Pattern] {
			t.Errorf("%s is in the table twice", rt.Pattern)
		}
		seen[rt.Pattern] = true

		method, path, ok := strings.Cut(rt.Pattern, " ")
		if !ok || method == "" || !strings.HasPrefix(path, "/internal/session/") {
			t.Errorf("%q is not \"METHOD /internal/session/...\"", rt.Pattern)
		}
		if len(rt.Roles) == 0 {
			t.Errorf("%s names no caller role", rt.Pattern)
		}
		seenRoles := map[servicekey.Role]bool{}
		for _, role := range rt.Roles {
			if role == "" {
				t.Errorf("%s names an empty caller role", rt.Pattern)
			}
			if seenRoles[role] {
				t.Errorf("%s names the role %q twice", rt.Pattern, role)
			}
			seenRoles[role] = true
		}
		if rt.Handler == nil {
			t.Errorf("%s has no handler", rt.Pattern)
		}
	}
	if len(seen) == 0 {
		t.Fatal("internalRoutes() is empty")
	}
}
