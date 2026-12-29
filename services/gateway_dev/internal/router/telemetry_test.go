package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Which entry of the table a /api/admin/telemetry request resolves to, and therefore which minimum role
// the edge applies: reads at viewer, the three triage actions at live_ops.
func TestTelemetryStaffRoutesResolveToTheRightRole(t *testing.T) {
	mux := http.NewServeMux()
	var hit *Route
	for _, r := range BuildRoutes() {
		r := r
		mux.HandleFunc(r.MuxPattern(), func(http.ResponseWriter, *http.Request) { hit = &r })
	}
	const id = "6f1c0c3e-8f0a-4a3a-9d54-0c1d2e3f4a5b"
	cases := []struct {
		method, path string
		want         Role
	}{
		{"GET", "/api/admin/telemetry/crashes", RoleViewer},
		{"GET", "/api/admin/telemetry/crashes/" + id, RoleViewer},
		{"GET", "/api/admin/telemetry/crashes/" + id + "/events/" + id + "/log", RoleViewer},
		{"GET", "/api/admin/telemetry/overview", RoleViewer},
		{"GET", "/api/admin/telemetry/events", RoleViewer},
		{"POST", "/api/admin/telemetry/crashes/" + id + "/resolve", RoleLiveOps},
		{"POST", "/api/admin/telemetry/crashes/" + id + "/ignore", RoleLiveOps},
		{"POST", "/api/admin/telemetry/crashes/" + id + "/reopen", RoleLiveOps},
		// Odd spellings of the same paths must not drop to the viewer bar.
		{"POST", "/api/admin/telemetry/crashes/" + id + "/%72esolve", RoleLiveOps},
		{"POST", "/api/admin/telemetry/crashes/./" + id + "/resolve", RoleLiveOps},
		{"POST", "/api/admin/telemetry/crashes/" + id + "/resolve/", RoleViewer}, // the upstream's 404, at the viewer bar
	}
	for _, c := range cases {
		hit = nil
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if hit == nil {
			// ServeMux cleaned the path and redirected: the redirect is answered before any handler, and
			// the redirected request is matched again, so it cannot reach a lower bar than its target.
			if rec.Code != http.StatusMovedPermanently && rec.Code != http.StatusTemporaryRedirect && rec.Code != http.StatusPermanentRedirect {
				t.Errorf("%s %s: no route and no redirect (%d)", c.method, c.path, rec.Code)
			}
			continue
		}
		if hit.Upstream != "telemetry" || hit.MinRole != c.want {
			t.Errorf("%s %s resolved to %s %s at role %d, want telemetry at %d", c.method, c.path, hit.Method, hit.Pattern, hit.MinRole, c.want)
		}
	}
}
