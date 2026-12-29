package router

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/classtest"
)

// TestEveryRouteHasClass is R26 over this service's own table: every row names a class in
// the registry, and it is an admin class, because this edge serves only the staff plane.
func TestEveryRouteHasClass(t *testing.T) {
	var rows []classtest.Row
	for _, r := range BuildRoutes() {
		if !strings.HasPrefix(r.Class, "admin.") {
			t.Errorf("%s has class %q on the staff edge", r.MuxPattern(), r.Class)
		}
		rows = append(rows, classtest.Row{Method: r.Method, Path: r.Pattern, Class: gatepolicy.Class(r.Class)})
	}
	classtest.Check(t, "gateway_dev", rows)
}
