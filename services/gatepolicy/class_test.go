package gatepolicy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRegistryComplete holds each registry row to §9 and to the rules that read it: a
// class is listed once, Gated is false for exactly the classes R23 and R31 never block,
// and only the classes §9 leaves unbound have nothing bound to them (R27).
func TestRegistryComplete(t *testing.T) {
	unbound := map[string]bool{"match.result": true}
	seen := map[string]bool{}
	var registry strings.Builder
	for _, c := range Classes {
		bound := "bound"
		if len(c.Bound) == 0 {
			bound = "unbound"
		}
		registry.WriteString(c.Name + " " + bound + "\n")
		if seen[c.Name] {
			t.Errorf("%s is listed twice", c.Name)
		}
		seen[c.Name] = true
		if want := !AlwaysExempt(c.Name) && !NeverGated(Class(c.Name)); c.Gated != want {
			t.Errorf("%s: Gated is %v, want %v", c.Name, c.Gated, want)
		}
		if (len(c.Bound) == 0) != unbound[c.Name] {
			t.Errorf("%s: bound to %v", c.Name, c.Bound)
		}
		if err := CheckRoute("GET /x", Class(c.Name)); err != nil {
			t.Errorf("%s: %v", c.Name, err)
		}
	}
	// For ci/scripts/route-classes.sh, which holds the bound column to the services'
	// tables (R40).
	if dir := os.Getenv("ROUTE_CLASSES_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "registry.txt"), []byte(registry.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCheckRouteRefusesWhatTheRegistryDoesNotHold is R26 for one route: no class, or a
// class outside the closed vocabulary, is an error that names the route.
func TestCheckRouteRefusesWhatTheRegistryDoesNotHold(t *testing.T) {
	for _, c := range []Class{"", "shop.buy", "Session.Read", "admin.*"} {
		err := CheckRoute("POST /api/player/shop/buy", c)
		if err == nil {
			t.Errorf("%q: accepted", c)
			continue
		}
		if !strings.Contains(err.Error(), "POST /api/player/shop/buy") {
			t.Errorf("%q: %v does not name the route", c, err)
		}
	}
}
