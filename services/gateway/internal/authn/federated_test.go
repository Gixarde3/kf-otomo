package authn

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"gateway/gateway/internal/router"
)

// A token admin-auth minted for a console's federated request (the fed claim) is refused on every
// staff route of the player gateway, after it has verified; any other token passes.
func TestRefuseFederated(t *testing.T) {
	pass := Middleware(func(_ router.Route, next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := &Claims{}
			if r.Header.Get("X-Test-Fed") != "" {
				c.Fed = "home"
			}
			next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), c)))
		})
	})
	reached := false
	h := RefuseFederated(pass)(router.Route{Group: router.GroupStaff}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("X-Test-Fed", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || reached {
		t.Fatalf("a federated token: %d, reached %v", rec.Code, reached)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if !reached {
		t.Fatal("an ordinary token was refused")
	}
}
