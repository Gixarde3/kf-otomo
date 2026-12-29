package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/classtest"
)

// TestEveryRouteHasClass is R26 over this service's table: every route names a class in
// the registry, a GET is admin.read and anything else admin.write.
func TestEveryRouteHasClass(t *testing.T) {
	var rows []classtest.Row
	for _, r := range Routes() {
		want := gatepolicy.ClassAdminWrite
		if r.Method == http.MethodGet {
			want = gatepolicy.ClassAdminRead
		}
		if r.Class != want {
			t.Errorf("%s: got %q, want %q", r.Pattern(), r.Class, want)
		}
		rows = append(rows, classtest.Row{Method: r.Method, Path: r.Path, Class: r.Class})
	}
	classtest.Check(t, "config", rows)
}

// TestCheckClassesRefusesToStart is R26 at start-up: the real table passes, and a row
// with no class or one outside the registry is refused, naming the route.
func TestCheckClassesRefusesToStart(t *testing.T) {
	if err := CheckClasses(); err != nil {
		t.Fatalf("the real table: %v", err)
	}
	for _, c := range []gatepolicy.Class{"", "config.write"} {
		routes := append(Routes(), Route{Method: http.MethodPost, Path: "/api/admin/config/x", Class: c})
		if err := checkClasses(routes); err == nil || !strings.Contains(err.Error(), "/api/admin/config/x") {
			t.Errorf("%q: %v", c, err)
		}
	}
}
