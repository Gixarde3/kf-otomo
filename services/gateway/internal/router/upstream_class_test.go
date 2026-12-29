package router

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/otomo-live/otomo/services/gatepolicy/classtest"
)

// TestUpstreamsClassAlike is the gateway's table against Session's and Auth's own: every
// route of theirs that this table serves resolves here to a row of the same class.
// Session and Auth enforce as well as the gateway (R38), so a path the two tables class
// differently gets two different answers in one window.
//
// The other tables are in other modules, so this runs under ci/scripts/route-classes.sh,
// which writes them first, and skips in this module's own suite.
func TestUpstreamsClassAlike(t *testing.T) {
	t.Run("compiled", func(t *testing.T) { upstreamsClassAlike(t, BuildRoutes()) })
	t.Run("modules", func(t *testing.T) { upstreamsClassAlike(t, moduleTable(t)) })
}

func upstreamsClassAlike(t *testing.T, routes []Route) {
	mux := http.NewServeMux()
	for i := range routes {
		mux.Handle(routes[i].MuxPattern(), http.NotFoundHandler())
	}
	byPattern := map[string]Route{}
	for _, r := range routes {
		byPattern[r.MuxPattern()] = r
	}
	param := regexp.MustCompile(`\{[^}]+\}`)

	for _, upstream := range []string{"session", "auth"} {
		served := 0
		for _, row := range classtest.Read(t, upstream) {
			req := httptest.NewRequest(row.Method, param.ReplaceAllString(row.Path, "p1"), nil)
			_, pattern := mux.Handler(req)
			hit, ok := byPattern[pattern]
			if !ok || hit.Upstream != upstream {
				continue // not served through this gateway: a staff route, or JWKS
			}
			served++
			if hit.Class != string(row.Class) {
				t.Errorf("%s %s: %s classes it %q, this table's %q classes it %q",
					row.Method, row.Path, upstream, row.Class, pattern, hit.Class)
			}
		}
		if served == 0 {
			t.Errorf("no %s route resolved here", upstream)
		}
	}
}
