package server

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/classtest"
)

// TestEveryRouteHasClass is R26 over this service's table, the prototype route included.
// Under ci/scripts/route-classes.sh it also writes the table, which the gateway's own
// table is checked against.
func TestEveryRouteHasClass(t *testing.T) {
	s := &Server{cfg: config.Config{PrototypeEnabled: true}}
	var rows []classtest.Row
	for _, r := range s.publicRoutes() {
		rows = append(rows, classtest.Row{Method: r.Method, Path: r.Path, Class: r.Class})
	}
	classtest.Check(t, "auth", rows)
	want := map[string]gatepolicy.Class{
		"POST /auth/anonymous":       gatepolicy.ClassAuthLogin,
		"POST /auth/prototype":       gatepolicy.ClassAuthLogin,
		"POST /auth/refresh":         gatepolicy.ClassAuthRefresh,
		"POST /auth/logout":          gatepolicy.ClassAuthRefresh,
		"GET /.well-known/jwks.json": gatepolicy.ClassAuthRefresh,
		"DELETE /auth/account":       gatepolicy.ClassSessionWrite,
		// design/21 §10.
		"POST /auth/steam":                       gatepolicy.ClassAuthLogin,
		"GET /auth/identities":                   gatepolicy.ClassAuthRefresh,
		"POST /auth/identities/steam":            gatepolicy.ClassAuthLogin,
		"POST /auth/google":                      gatepolicy.ClassAuthLogin,
		"POST /auth/identities/google":           gatepolicy.ClassAuthLogin,
		"POST /auth/oauth/{provider}":            gatepolicy.ClassAuthLogin,
		"POST /auth/identities/oauth/{provider}": gatepolicy.ClassAuthLogin,
		"DELETE /auth/identities/{method}":       gatepolicy.ClassSessionWrite,
	}
	for _, r := range s.publicRoutes() {
		key := r.Method + " " + r.Path
		if _, ok := gatepolicy.ClassNamed(string(r.Class)); !ok {
			t.Errorf("%s has class %q, which is not in the registry", key, r.Class)
		}
		if class, ok := want[key]; ok && r.Class != class {
			t.Errorf("%s: got %q, want %q", key, r.Class, class)
		}
		delete(want, key)
	}
	for key := range want {
		t.Errorf("%s is not on the table", key)
	}
}

// TestCheckClassesRefusesToStart is R26 at start-up: the real table passes, and a row with
// no class or one outside the registry is refused, naming the route.
func TestCheckClassesRefusesToStart(t *testing.T) {
	if err := CheckClasses(); err != nil {
		t.Fatalf("the real table: %v", err)
	}
	for _, c := range []gatepolicy.Class{"", "auth.signup"} {
		routes := append(publicRoutes(true), api.Route{Method: "POST", Path: "/auth/signup", Class: c})
		err := checkClasses(routes)
		if err == nil || !strings.Contains(err.Error(), "/auth/signup") {
			t.Errorf("%q: %v", c, err)
		}
	}
}
