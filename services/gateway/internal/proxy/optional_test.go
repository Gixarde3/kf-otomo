package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"gateway/gateway/internal/router"
)

// An optional service that is not deployed is a 404 not_available, so the SDK stops; any other upstream (and a
// running telemetry that fails mid-request) stays a 502.
func TestAnOptionalUpstreamThatIsNotDeployedAnswers404(t *testing.T) {
	dead, _ := url.Parse("http://127.0.0.1:1") // nothing listens
	reg := NewRegistry(map[string]*url.URL{"telemetry": dead, "economy": dead, "chat": dead, "matchmaker": dead, "allocator": dead, "session": dead})
	for name, want := range map[string]int{"telemetry": http.StatusNotFound, "economy": http.StatusNotFound, "chat": http.StatusNotFound, "matchmaker": http.StatusNotFound, "allocator": http.StatusNotFound, "session": http.StatusBadGateway} {
		rec := httptest.NewRecorder()
		reg.HandlerFor(router.Route{Method: "POST", Pattern: "/x", Upstream: name}).ServeHTTP(rec, httptest.NewRequest("POST", "/x", nil))
		if rec.Code != want {
			t.Errorf("%s: %d, want %d (%s)", name, rec.Code, want, rec.Body)
		}
	}
	rec := httptest.NewRecorder()
	reg.HandlerFor(router.Route{Method: "POST", Pattern: "/x", Upstream: "telemetry"}).ServeHTTP(rec, httptest.NewRequest("POST", "/x", nil))
	if !contains(rec.Body.String(), "not_available") {
		t.Errorf("body %s", rec.Body)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
