package server

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/classtest"
	"github.com/otomo-live/otomo/services/session/internal/api"
)

// TestCheckClassesRefusesToStart is R26 at start-up: the real tables pass, and a route
// with no class, a class outside the registry, or a player class on the internal listener
// is an error that names the route.
func TestCheckClassesRefusesToStart(t *testing.T) {
	if err := CheckClasses(); err != nil {
		t.Fatalf("the real tables: %v", err)
	}
	player := func(c gatepolicy.Class) []api.Route {
		return []api.Route{{Method: "POST", Path: "/api/player/session/shop", Group: api.GroupPlayer, Class: c}}
	}
	internal := func(c gatepolicy.Class) []internalRoute {
		return []internalRoute{{Pattern: "POST /internal/session/x", Class: c}}
	}
	for name, err := range map[string]error{
		"public, no class":             checkClasses(player(""), nil),
		"public, unknown class":        checkClasses(player("shop.buy"), nil),
		"internal, no class":           checkClasses(nil, internal("")),
		"internal, a player class":     checkClasses(nil, internal(gatepolicy.ClassSessionWrite)),
		"internal, after a good table": checkClasses(api.Routes(), internal("")),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if !strings.Contains(err.Error(), "/shop") && !strings.Contains(err.Error(), "/internal/session/x") {
			t.Errorf("%s: %v does not name the route", name, err)
		}
	}
}

// TestInternalRoutesAreInternal writes the internal listener's table for
// ci/scripts/route-classes.sh, which holds R40's bound column to it.
func TestInternalRoutesAreInternal(t *testing.T) {
	var rows []classtest.Row
	for _, rt := range internalRoutes() {
		method, path, _ := strings.Cut(rt.Pattern, " ")
		rows = append(rows, classtest.Row{Method: method, Path: path, Class: rt.Class})
	}
	classtest.Check(t, "session_internal", rows)
}
