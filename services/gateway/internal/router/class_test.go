package router

import (
	"net/http"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/classtest"
)

// TestEveryRouteHasClass is R26 over this service's own table: every row names a class in
// the registry. It checks the table GATEWAY_MODULE_ROUTES serves as well, and writes it out
// as gateway_modules, so ci/scripts/route-classes.sh holds the routes a module manifest
// declares to the same rules as the compiled ones.
func TestEveryRouteHasClass(t *testing.T) {
	classtest.Check(t, "gateway", classRows(BuildRoutes()))
	classtest.Check(t, "gateway_modules", classRows(moduleTable(t)))
}

func classRows(routes []Route) []classtest.Row {
	var rows []classtest.Row
	for _, r := range routes {
		rows = append(rows, classtest.Row{Method: r.Method, Path: r.Pattern, Class: gatepolicy.Class(r.Class)})
	}
	return rows
}

// TestEveryPlayerWriteIsGated is the first clause of the ops gates' acceptance criteria: a route that
// changes something must have a class a hard gate stops. Only auth.refresh's own routes
// may pass one, and they are listed here by name so a new one is a decision.
func TestEveryPlayerWriteIsGated(t *testing.T) {
	for _, r := range BuildRoutes() {
		if r.Method == http.MethodGet {
			continue
		}
		info, ok := gatepolicy.ClassNamed(r.Class)
		if !ok {
			t.Errorf("%s has no known class", r.MuxPattern())
			continue
		}
		// The economy's webhooks are a store's or a processor's server, not a client: they carry
		// the internal class on purpose (design/47), and they are listed by prefix so a new row
		// outside it is still a decision.
		if !info.Gated && r.Pattern != "/auth/" && !strings.HasPrefix(r.Pattern, "/webhooks/economy/") {
			t.Errorf("%s can change state and its class %q is never gated", r.MuxPattern(), r.Class)
		}
	}
}

// TestSessionClassesAreTheSpecs reads §9's "Bound today to" column off the table.
func TestSessionClassesAreTheSpecs(t *testing.T) {
	want := map[string]gatepolicy.Class{
		"POST /auth/anonymous":                                       gatepolicy.ClassAuthLogin,
		"POST /api/player/session/me/init":                           gatepolicy.ClassSessionBoot,
		"GET /api/player/session/me":                                 gatepolicy.ClassSessionBoot,
		"PATCH /api/player/session/me":                               gatepolicy.ClassSessionBoot,
		"POST /api/player/session/presence/heartbeat":                gatepolicy.ClassSessionBoot,
		"GET /api/player/session/friends":                            gatepolicy.ClassSessionRead,
		"GET /api/player/session/blocks":                             gatepolicy.ClassSessionRead,
		"GET /api/player/session/party":                              gatepolicy.ClassSessionRead,
		"GET /api/player/session/rank/board":                         gatepolicy.ClassSessionRead,
		"GET /api/player/session/experiments":                        gatepolicy.ClassSessionRead,
		"POST /api/player/session/experiments/{experiment}/exposure": gatepolicy.ClassSessionWrite,
		"GET /api/player/session/display":                            gatepolicy.ClassSessionRead,
		"PUT /api/player/session/display/{slot}":                     gatepolicy.ClassSessionWrite,
		"DELETE /api/player/session/display/{slot}":                  gatepolicy.ClassSessionWrite,
		"/api/player/session/events":                                 gatepolicy.ClassSessionRead,
		"PATCH /api/player/session/party/settings":                   gatepolicy.ClassSessionWrite,
		"POST /api/player/session/party/ready":                       gatepolicy.ClassSessionWrite,
		"POST /api/player/session/party/launch":                      gatepolicy.ClassMatchStart,
		"POST /api/player/session/party/launch/ticket":               gatepolicy.ClassMatchStart,
		"GET /patch/v1/live/manifest":                                gatepolicy.ClassPatchRead,
		"GET /patch/v1/blob/":                                        gatepolicy.ClassPatchRead,
		"GET /api/player/chat/v1/channels/{kind}/{scope}/messages":   gatepolicy.ClassSessionRead,
		"POST /api/player/chat/v1/channels/{kind}/{scope}/messages":  gatepolicy.ClassSessionWrite,
		"POST /api/player/chat/v1/channels/{kind}/{scope}/typing":    gatepolicy.ClassSessionWrite,
		"/api/player/chat/":                                          gatepolicy.ClassSessionWrite,
		"GET /api/player/economy/":                                   gatepolicy.ClassEconomyRead,
		"/api/player/economy/":                                       gatepolicy.ClassEconomyWrite,
		"POST /api/player/telemetry/batch":                           gatepolicy.ClassTelemetryWrite,
		"POST /api/player/telemetry/crash":                           gatepolicy.ClassDiagnosticsUpload,
	}
	got := map[string]string{}
	for _, r := range BuildRoutes() {
		got[r.MuxPattern()] = r.Class
	}
	for pattern, class := range want {
		if got[pattern] != string(class) {
			t.Errorf("%s: got %q, want %q", pattern, got[pattern], class)
		}
	}
}
