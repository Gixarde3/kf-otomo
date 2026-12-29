package router

// Review test (2026-10-28): which entry of the table a /api/admin/economy request resolves to, and
// therefore which minimum role the edge applies.

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReviewEconomyStaffRoutesResolve(t *testing.T) {
	mux := http.NewServeMux()
	var hit *Route
	for _, r := range BuildRoutes() {
		r := r
		mux.HandleFunc(r.MuxPattern(), func(http.ResponseWriter, *http.Request) { hit = &r })
	}
	cases := []struct {
		method, path string
		want         Role
	}{
		{"POST", "/api/admin/economy/grants", RoleLiveOps},
		{"POST", "/api/admin/economy/gift-campaigns", RoleLiveOps},
		{"POST", "/api/admin/economy/gift-campaigns/0b0f6d0c-9f1c-4a5e-8f39-1c2d3e4f5a6b/cancel", RoleLiveOps},
		{"GET", "/api/admin/economy/gift-campaigns", RoleViewer},
		{"GET", "/api/admin/economy/gift-options", RoleViewer},
		{"GET", "/api/admin/economy/grants", RoleViewer},
		{"POST", "/api/admin/economy/grants/", RoleViewer},
		{"POST", "/api/admin/economy/%67rants", RoleLiveOps},
		{"POST", "/api/admin/economy/./grants", RoleLiveOps},
		{"GET", "/api/admin/economy/players/x", RoleViewer},
		{"GET", "/api/admin/economy/players/x/entitlements", RoleViewer},
		{"GET", "/api/admin/economy/reconciliation", RoleViewer},
		{"POST", "/api/admin/economy/purchases/x/refund", RoleLiveOps},
		{"POST", "/api/admin/economy/purchases/x/regrant", RoleLiveOps},
		{"GET", "/api/admin/economy/players/x/purchases", RoleViewer},
	}
	for _, c := range cases {
		hit = nil
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if hit == nil {
			t.Logf("%s %-38s -> %d (no route; ServeMux answered)", c.method, c.path, rec.Code)
			continue
		}
		t.Logf("%s %-38s -> %s %s upstream=%s min=%d", c.method, c.path, hit.Method, hit.Pattern, hit.Upstream, hit.MinRole)
		if hit.Upstream != "economy" || hit.MinRole != c.want {
			t.Errorf("%s %s resolved to %s %s at role %d, want economy at %d", c.method, c.path, hit.Method, hit.Pattern, hit.MinRole, c.want)
		}
	}
}
