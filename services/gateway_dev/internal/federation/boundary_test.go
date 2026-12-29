package federation

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// Every rule names a route this gateway really serves, with a bar no lower than the route table's:
// a typo in the allow-list would otherwise be a rule that matches nothing, or worse, something else.
func TestEveryRuleIsARouteOfTheTable(t *testing.T) {
	mux := http.NewServeMux()
	byPat := map[string]router.Route{}
	for _, r := range append(router.BuildRoutes(), router.LocalRoutes()...) {
		mux.Handle(r.MuxPattern(), http.NotFoundHandler())
		byPat[r.MuxPattern()] = r
	}
	seg := regexp.MustCompile(`\{[^}]+\}`)
	for _, rule := range Rules() {
		p := seg.ReplaceAllString(rule.Pattern, "x")
		_, pat := mux.Handler(&http.Request{Method: rule.Method, URL: &url.URL{Path: p}, Host: "x", Header: http.Header{}})
		row, ok := byPat[pat]
		if !ok {
			t.Errorf("%s %s matches no route of the table", rule.Method, rule.Pattern)
			continue
		}
		if row.Group != router.GroupStaff {
			t.Errorf("%s %s rides %s, which is not a staff route", rule.Method, rule.Pattern, pat)
		}
		if rule.MinRole < row.MinRole {
			t.Errorf("%s %s: the boundary's bar %s is below the table's %s", rule.Method, rule.Pattern, rule.MinRole, row.MinRole)
		}
		if rule.MinRole > router.RoleLiveOps || rule.MinRole < router.RoleViewer {
			t.Errorf("%s %s: a jurisdiction role is viewer or live_ops", rule.Method, rule.Pattern)
		}
	}
}

// The prefixes whose services hold players' data, or staff accounts: nothing under them is on the
// allow-list, by any method, whatever routes they grow.
var playerPrefixes = []string{
	"/api/admin/session/", "/api/admin/economy/", "/api/admin/telemetry/", "/api/admin/patch/",
	"/api/admin/users", "/api/admin/auth/", "/admin-auth/", "/api/admin/dashboard/logs", "/api/admin/dashboard/audit",
	"/api/admin/ops/audit", "/api/admin/mcp", "/mcp",
}

func TestNoRuleReachesPlayerData(t *testing.T) {
	for _, rule := range Rules() {
		for _, p := range playerPrefixes {
			if strings.HasPrefix(rule.Pattern, p) {
				t.Errorf("%s %s is on the allow-list but under %s", rule.Method, rule.Pattern, p)
			}
		}
	}
	// And every row of the table under those prefixes is refused, for every method.
	b := NewBoundary()
	seg := regexp.MustCompile(`\{[^}]+\}`)
	for _, r := range router.BuildRoutes() {
		p := seg.ReplaceAllString(r.Pattern, "x")
		for _, pre := range playerPrefixes {
			if !strings.HasPrefix(p, pre) {
				continue
			}
			for _, m := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"} {
				for _, path := range []string{p, strings.TrimSuffix(p, "/") + "/x"} {
					if _, code := b.Classify(m, path); code == "" {
						t.Errorf("%s %s crosses the boundary", m, path)
					}
				}
			}
		}
	}
}

func TestClassify(t *testing.T) {
	b := NewBoundary()
	for _, c := range []struct {
		method, path string
		class        Class
		code         string
	}{
		{"GET", "/api/admin/fleet", ClassCapacity, ""},
		{"HEAD", "/api/admin/fleet", ClassCapacity, ""},
		{"GET", "/api/admin/dashboard/services/gateway/series", ClassMetrics, ""},
		{"GET", "/api/admin/config/channels/live/releases", ClassReleases, ""},
		{"PUT", "/api/admin/ops/maintenance", ClassOperations, ""},
		{"POST", "/api/admin/config/channels/live/releases", "", CodeOutsideBoundary},
		{"POST", "/api/admin/fleet/regions", "", CodeOutsideBoundary},
		{"GET", "/api/admin/fleet/", "", CodeBadPath},
		{"GET", "/api/admin/dashboard/services/gateway/series/x", "", CodeOutsideBoundary},
		{"GET", "/api/admin/dashboard/services/../logs", "", CodeBadPath},
		{"GET", "/api/admin/dashboard/services/%2e%2e/logs", "", CodeBadPath},
		{"GET", "/api/admin//fleet", "", CodeBadPath},
		{"GET", "", "", CodeBadPath},
		{"GET", "/fed/x/api/admin/fleet", "", CodeOutsideBoundary},
		{"GET", "/env/x/api/admin/fleet", "", CodeOutsideBoundary},
	} {
		rule, code := b.Classify(c.method, c.path)
		if code != c.code || rule.Class != c.class {
			t.Errorf("%s %s = %q %q, want %q %q", c.method, c.path, rule.Class, code, c.class, c.code)
		}
	}
}

func TestParseRoleNeverAdmin(t *testing.T) {
	if ParseRole("admin") != 0 || ParseRole("") != 0 || ParseRole("Viewer") != 0 {
		t.Fatal("only viewer and live_ops are jurisdiction roles")
	}
	if ParseRole("viewer") != router.RoleViewer || ParseRole("live_ops") != router.RoleLiveOps {
		t.Fatal("viewer and live_ops")
	}
	if RoleCap(router.RoleLiveOps, router.RoleViewer) != router.RoleViewer || RoleCap(0, router.RoleLiveOps) != 0 {
		t.Fatal("the cap is the lower role")
	}
}
