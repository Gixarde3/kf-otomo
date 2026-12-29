package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/classtest"
)

// TestEveryRouteHasClass is R26 over this service's table: every route names a class in
// the registry, a staff route is an admin class, and a player route that changes
// something can be stopped. Under ci/scripts/route-classes.sh it also writes the table,
// which the gateway's own table is checked against.
func TestEveryRouteHasClass(t *testing.T) {
	var rows []classtest.Row
	for _, r := range Routes() {
		rows = append(rows, classtest.Row{Method: r.Method, Path: r.Path, Class: r.Class})
	}
	classtest.Check(t, "session", rows)
	for _, r := range Routes() {
		info, ok := gatepolicy.ClassNamed(string(r.Class))
		if !ok {
			t.Errorf("%s has class %q, which is not in the registry", r.Pattern(), r.Class)
			continue
		}
		switch {
		case r.Group == GroupStaff && !strings.HasPrefix(string(r.Class), "admin."):
			t.Errorf("staff route %s has class %q", r.Pattern(), r.Class)
		case r.Group == GroupPlayer && !info.Gated:
			t.Errorf("player route %s has class %q, which no window stops", r.Pattern(), r.Class)
		case r.Group == GroupPlayer && r.Method != http.MethodGet && r.Class == gatepolicy.ClassSessionRead:
			t.Errorf("%s changes state and is classed as a read", r.Pattern())
		}
	}
}

// TestClassesAreTheSpecs reads §9's "Bound today to" column off the table.
func TestClassesAreTheSpecs(t *testing.T) {
	want := map[string]gatepolicy.Class{
		"POST /api/player/session/me/init":                   gatepolicy.ClassSessionBoot,
		"GET /api/player/session/me":                         gatepolicy.ClassSessionBoot,
		"PATCH /api/player/session/me":                       gatepolicy.ClassSessionBoot,
		"POST /api/player/session/presence/heartbeat":        gatepolicy.ClassSessionBoot,
		"GET /api/player/session/friends":                    gatepolicy.ClassSessionRead,
		"GET /api/player/session/blocks":                     gatepolicy.ClassSessionRead,
		"GET /api/player/session/party":                      gatepolicy.ClassSessionRead,
		"GET /api/player/session/display":                    gatepolicy.ClassSessionRead,
		"PUT /api/player/session/display/{slot}":             gatepolicy.ClassSessionWrite,
		"DELETE /api/player/session/display/{slot}":          gatepolicy.ClassSessionWrite,
		"GET /api/player/session/events":                     gatepolicy.ClassSessionRead,
		"PATCH /api/player/session/party/settings":           gatepolicy.ClassSessionWrite,
		"POST /api/player/session/party/ready":               gatepolicy.ClassSessionWrite,
		"POST /api/player/session/party/launch":              gatepolicy.ClassMatchStart,
		"POST /api/player/session/party/launch/ticket":       gatepolicy.ClassMatchStart,
		"GET /api/admin/session/audit":                       gatepolicy.ClassAdminRead,
		"POST /api/admin/session/parties/{party_id}/disband": gatepolicy.ClassAdminWrite,
	}
	got := map[string]gatepolicy.Class{}
	for _, r := range Routes() {
		got[r.Pattern()] = r.Class
	}
	for pattern, class := range want {
		if got[pattern] != class {
			t.Errorf("%s: got %q, want %q", pattern, got[pattern], class)
		}
	}
}
