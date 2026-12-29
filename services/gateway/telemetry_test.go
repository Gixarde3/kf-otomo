package main

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"gateway/gateway/internal/router"
)

// Every telemetry pattern must be a real route, and every telemetry row must be in the set: a row left on
// the general bucket would let a client flushing an offline queue spend the budget a session needs
// (design/36).
func TestTelemetryPatterns_CoverEveryTelemetryRow(t *testing.T) {
	patterns := make(map[string]bool)
	for _, r := range router.BuildRoutes() {
		patterns[r.Pattern] = true
		if r.Upstream == "telemetry" && !telemetryPatterns[r.Pattern] {
			t.Errorf("%s is not in telemetryPatterns", r.MuxPattern())
		}
	}
	for p := range telemetryPatterns {
		if !patterns[p] {
			t.Errorf("telemetry pattern %q is not a route in router.BuildRoutes()", p)
		}
	}
}

// The two rows are exact, one method each, player group, and carry the classes design/36 names.
func TestTelemetryRoutesAreClosed(t *testing.T) {
	var n int
	for _, r := range router.BuildRoutes() {
		if r.Upstream != "telemetry" {
			continue
		}
		n++
		if r.Method != "POST" || r.Group != router.GroupPlayer || strings.HasSuffix(r.Pattern, "/") || r.MaxBody == 0 {
			t.Errorf("%s: want an exact POST player row with its own body cap, got group %s method %s cap %d", r.Pattern, r.Group, r.Method, r.MaxBody)
		}
	}
	if n != 2 {
		t.Errorf("%d telemetry rows, want 2", n)
	}
}

func TestTelemetry_OnlyTheTwoExactPostsAreReachable(t *testing.T) {
	t.Run("compiled", func(t *testing.T) { onlyTheTwoExactPostsAreReachable(t, nil) })
	// The same, with the rows served from services/gateway/modules/telemetry/module.json.
	t.Run("module manifest", func(t *testing.T) {
		onlyTheTwoExactPostsAreReachable(t, map[string]string{"GATEWAY_MODULE_ROUTES": "1"})
	})
}

func onlyTheTwoExactPostsAreReachable(t *testing.T, env map[string]string) {
	gw := buildTestGW(t, env)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/player/telemetry/batch"},
		{http.MethodPut, "/api/player/telemetry/crash"},
		{http.MethodPost, "/api/player/telemetry/batch/extra"},
		{http.MethodPost, "/api/player/telemetry/"},
		{http.MethodPost, "/api/player/telemetry"},
		{http.MethodGet, "/api/player/telemetry/crashes"},
		{http.MethodGet, "/api/admin/telemetry/crashes"}, // the staff plane is gateway_dev's
	} {
		if status, _, proxied := gw.doProxied(t, c.method, c.path, gw.playerTok); status < 400 || proxied {
			t.Errorf("%s %s: status=%d proxied=%v, want 4xx and not proxied", c.method, c.path, status, proxied)
		}
	}
	for _, p := range []string{"/api/player/telemetry/batch", "/api/player/telemetry/crash"} {
		if status, _, proxied := gw.doProxied(t, http.MethodPost, p, gw.playerTok); status != http.StatusOK || !proxied {
			t.Errorf("POST %s with a player token: status=%d proxied=%v, want 200 proxied", p, status, proxied)
		}
		if status, code, proxied := gw.doProxied(t, http.MethodPost, p, ""); status != http.StatusUnauthorized || code != "missing_token" || proxied {
			t.Errorf("POST %s with no token: status=%d code=%q proxied=%v", p, status, code, proxied)
		}
		if status, _, proxied := gw.doProxied(t, http.MethodPost, p, gw.staffTok); status != http.StatusUnauthorized || proxied {
			t.Errorf("POST %s with a staff token: status=%d proxied=%v", p, status, proxied)
		}
	}
}

// The edge cuts a body off at its own cap before the bytes reach the service.
func TestTelemetry_BodyCapsAreEnforcedAtTheEdge(t *testing.T) {
	gw := buildTestGW(t, nil)
	for path, cap := range map[string]int{"/api/player/telemetry/batch": 128 << 10, "/api/player/telemetry/crash": 512 << 10} {
		post := func(size int) (int, bool) {
			before := gw.upstreamHits.Load()
			req, _ := http.NewRequest(http.MethodPost, gw.url+path, bytes.NewReader(make([]byte, size)))
			req.Header.Set("Authorization", "Bearer "+gw.playerTok)
			resp, err := gw.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			return resp.StatusCode, gw.upstreamHits.Load() > before
		}
		if status, proxied := post(cap); status != http.StatusOK || !proxied {
			t.Errorf("%s at its cap: status=%d proxied=%v", path, status, proxied)
		}
		if status, proxied := post(cap + 1); status != http.StatusRequestEntityTooLarge || proxied {
			t.Errorf("%s one byte over its cap: status=%d proxied=%v, want 413 not proxied", path, status, proxied)
		}
	}
}

// design/36: the telemetry routes have a bucket of their own. With room for one telemetry call and two
// others, a second telemetry call is a 429 that never reaches the service, and neither has spent
// anything the session routes need.
func TestRateLimit_TelemetryRoutesHaveTheirOwnBucket(t *testing.T) {
	gw := buildTestGW(t, map[string]string{
		"GATEWAY_RATE_LIMIT_RPS":             "1",
		"GATEWAY_RATE_LIMIT_BURST":           "2",
		"GATEWAY_TELEMETRY_RATE_LIMIT_RPS":   "1",
		"GATEWAY_TELEMETRY_RATE_LIMIT_BURST": "1",
	})
	if status, _, proxied := gw.doProxied(t, http.MethodPost, "/api/player/telemetry/batch", gw.playerTok); status != http.StatusOK || !proxied {
		t.Fatalf("first telemetry call: status=%d proxied=%v", status, proxied)
	}
	if status, code, proxied := gw.doProxied(t, http.MethodPost, "/api/player/telemetry/crash", gw.playerTok); status != http.StatusTooManyRequests || code != "rate_limit_exceeded" || proxied {
		t.Errorf("second telemetry call: status=%d code=%q proxied=%v, want 429 rate_limit_exceeded, not proxied", status, code, proxied)
	}
	for i := 0; i < 2; i++ {
		if status, _, _ := gw.doProxied(t, http.MethodGet, "/api/player/session/x", gw.playerTok); status != http.StatusOK {
			t.Errorf("session request %d after the telemetry calls: status=%d, want 200", i, status)
		}
	}
}
