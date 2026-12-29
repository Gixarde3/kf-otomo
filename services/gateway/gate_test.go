package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gateway/gateway/internal/router"

	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"
)

var requestID = regexp.MustCompile(`"request_id":"[^"]+"`)

// windowTimes is a window around the moment the test runs, in whole hours, as ops stores
// one. Hours, so a test that crosses a minute still reads the same text.
func windowTimes() (string, string) {
	now := time.Now().UTC().Truncate(time.Hour)
	return now.Add(-time.Hour).Format(time.RFC3339), now.Add(2 * time.Hour).Format(time.RFC3339)
}

func snapshotBody(mode string, blockLogin bool, exempt string) string {
	starts, ends := windowTimes()
	return `{"schema":1,"revision":812,"server_time":"` + time.Now().UTC().Format(time.RFC3339) + `",
	 "maintenance":{"revision":47,"mode":"` + mode + `","block_login":` + map[bool]string{true: "true", false: "false"}[blockLogin] + `,
	   "starts_at":"` + starts + `","ends_at":"` + ends + `",
	   "warn_lead_seconds":0,"exempt_classes":[` + exempt + `],
	   "notice":{"id":"ntc_20261021_abc123","title":{"default":"Scheduled maintenance"},"message":{"default":"We are back soon."}},
	   "updated_by":"x","updated_at":"2026-10-21T08:10:04Z"},
	 "update":{"channels":{"live":{"release_id":42,"manifest_etag":"\"9f\"","synced_at":"2026-10-21T09:04:02Z","min_client_version":"1.4.0",
	   "client_update":{"latest_version":"1.4.2","min_version":{"default":"1.4.0"},"launcher":"custom","action":{"type":"url","url":"https://downloads.example.com/game"},
	     "message":{"default":"Update to keep playing."},"support_url":null,"store_links":{},"steam_appid":null}}},"gates":[]}}`
}

// gatedGW is the gateway with its real wiring and a fake ops. The harness's env holds the
// keys, so these go through the same parsing a deployment does.
func gatedGW(t *testing.T, version, maintenance, body string) *testGW {
	t.Helper()
	var served atomic.Bool
	ops := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		served.Store(true)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(ops.Close)
	key := filepath.Join(t.TempDir(), "ops_gateway.key")
	if err := os.WriteFile(key, []byte("test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gw := buildTestGW(t, map[string]string{
		"GATE_SNAPSHOT_URL": ops.URL, "GATE_SERVICE_KEY_PATH": key,
		"GATE_ENFORCE_CLIENT_VERSION": version, "GATE_ENFORCE_MAINTENANCE": maintenance,
		"GATE_SNAPSHOT_REFRESH": "20ms",
	})
	// The snapshot arrives on the enforcer's first fetch; wait for it, and for the
	// one tick after, so no test races the cold start.
	deadline := time.Now().Add(5 * time.Second)
	for !served.Load() {
		if time.Now().After(deadline) {
			t.Fatal("ops was never asked for a snapshot")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond)
	return gw
}

func (gw *testGW) call(t *testing.T, method, path, token, version string) (*http.Response, string, bool) {
	t.Helper()
	req, err := http.NewRequest(method, gw.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if version != "" {
		req.Header.Set(clientgate.HeaderVersion, version)
	}
	before := gw.upstreamHits.Load()
	resp, err := gw.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw), gw.upstreamHits.Load() > before
}

// TestGateMiddlewareStopsAWriteBeforeTheUpstream is the hard half of the ops gates'
// acceptance criteria and the bypass check: a route that would otherwise write to Session is refused with
// the typed body, and the upstream is never called.
func TestGateMiddlewareStopsAWriteBeforeTheUpstream(t *testing.T) {
	gw := gatedGW(t, "enforce", "enforce", snapshotBody("hard", false, ""))
	resp, body, proxied := gw.call(t, http.MethodPost, "/api/player/session/party/leave", gw.playerTok, "1.4.0")
	if resp.StatusCode != http.StatusServiceUnavailable || proxied {
		t.Fatalf("status %d proxied %v body %s", resp.StatusCode, proxied, body)
	}
	if got := resp.Header.Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After %q", got)
	}
	// The same text as the bypass tests in Session and Auth, so all three answer alike.
	starts, ends := windowTimes()
	want := `{"error":{"code":"maintenance","message":"We are back soon.","request_id":"X","details":{"notice_id":"ntc_20261021_abc123",` +
		`"title":{"default":"Scheduled maintenance"},"message":{"default":"We are back soon."},` +
		`"starts_at":"` + starts + `","ends_at":"` + ends + `","retry_after":60,"snapshot_revision":812}}}` + "\n"
	if got := requestID.ReplaceAllString(body, `"request_id":"X"`); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// TestGateMiddlewareCoversTheTable sweeps the whole table in a hard window: every row the
// spec gates is refused and unproxied, and every row it does not is proxied. Enumerating
// the table means a future route is covered without editing this test.
func TestGateMiddlewareCoversTheTable(t *testing.T) {
	gw := gatedGW(t, "off", "enforce", snapshotBody("hard", false, ""))
	for _, r := range router.BuildRoutes() {
		token := ""
		switch r.Group {
		case router.GroupPlayer:
			token = gw.playerTok
		case router.GroupStaff:
			token = gw.staffTok
		}
		var wantOpen bool
		switch r.Class {
		case "patch.read", "auth.refresh", "auth.login": // login: block_login is off (R22)
			wantOpen = true
		case "internal": // a store's webhook: never gated (design/47)
			wantOpen = true
		}
		resp, body, proxied := gw.call(t, probeMethod(r), probePath(r), token, "1.4.0")
		if wantOpen != proxied || (!wantOpen && resp.StatusCode != http.StatusServiceUnavailable) {
			t.Errorf("%s (%s): status %d proxied %v, want open=%v: %s", r.MuxPattern(), r.Class, resp.StatusCode, proxied, wantOpen, body)
		}
	}
}

// TestGateMiddlewareRunsAfterAuth is R35: a bad token is a 401, not news of a window.
func TestGateMiddlewareRunsAfterAuth(t *testing.T) {
	gw := gatedGW(t, "enforce", "enforce", snapshotBody("hard", false, ""))
	if resp, body, proxied := gw.call(t, http.MethodGet, "/api/player/session/me", "not-a-token", "1.4.0"); resp.StatusCode != http.StatusUnauthorized || proxied {
		t.Fatalf("status %d proxied %v: %s", resp.StatusCode, proxied, body)
	}
}

// TestGateMiddlewareExemptClassIsWarned is §18's manual step 4: an exempt class passes a
// hard window and still carries the notice (R24).
func TestGateMiddlewareExemptClassIsWarned(t *testing.T) {
	gw := gatedGW(t, "enforce", "enforce", snapshotBody("hard", false, `"session.read"`))
	resp, body, proxied := gw.call(t, http.MethodGet, "/api/player/session/friends", gw.playerTok, "1.4.0")
	if resp.StatusCode != http.StatusOK || !proxied {
		t.Fatalf("status %d proxied %v: %s", resp.StatusCode, proxied, body)
	}
	if resp.Header.Get(enforcer.HeaderMaintenance) != "warning" || resp.Header.Get(enforcer.HeaderNoticeID) != "ntc_20261021_abc123" ||
		resp.Header.Get(enforcer.HeaderNoticeTitle) != "Scheduled maintenance" {
		t.Fatalf("headers %v", resp.Header)
	}
	if resp, _, proxied := gw.call(t, http.MethodPost, "/api/player/session/party/ready", gw.playerTok, "1.4.0"); proxied {
		t.Fatalf("a class that is not exempt passed: %d", resp.StatusCode)
	}
}

// TestGateMiddlewareBlockLogin is R22 at the edge: block_login closes login and leaves the
// refresh, so a player in a match keeps a working token.
func TestGateMiddlewareBlockLogin(t *testing.T) {
	gw := gatedGW(t, "enforce", "enforce", snapshotBody("hard", true, ""))
	if resp, body, proxied := gw.call(t, http.MethodPost, "/auth/anonymous", "", "1.4.0"); resp.StatusCode != http.StatusServiceUnavailable || proxied {
		t.Fatalf("login: %d proxied %v: %s", resp.StatusCode, proxied, body)
	}
	if resp, body, proxied := gw.call(t, http.MethodPost, "/auth/refresh", "", "1.4.0"); !proxied {
		t.Fatalf("refresh: %d: %s", resp.StatusCode, body)
	}
	if resp, body, proxied := gw.call(t, http.MethodDelete, "/auth/account", "", "1.4.0"); resp.StatusCode != http.StatusServiceUnavailable || proxied {
		t.Fatalf("erasure: %d proxied %v: %s", resp.StatusCode, proxied, body)
	}
}

// TestGateMiddlewareLeavesLogoutOpenToAnOldBuild: Auth runs the update check on a refresh
// (R37), and logout stays open to every build.
func TestGateMiddlewareLeavesLogoutOpenToAnOldBuild(t *testing.T) {
	gw := gatedGW(t, "enforce", "enforce", snapshotBody("hard", true, ""))
	if resp, body, proxied := gw.call(t, http.MethodPost, "/auth/logout", "", "1.0.0"); !proxied {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
}

// TestGateMiddlewareOldClientGets426 is §11.1's other body, at the edge, with the gate
// the release published, and a current build unaffected.
func TestGateMiddlewareOldClientGets426(t *testing.T) {
	gw := gatedGW(t, "enforce", "off", snapshotBody("off", false, ""))
	resp, body, proxied := gw.call(t, http.MethodPost, "/api/player/session/party/ready", gw.playerTok, "1.3.8")
	if resp.StatusCode != http.StatusUpgradeRequired || proxied {
		t.Fatalf("status %d proxied %v: %s", resp.StatusCode, proxied, body)
	}
	for _, want := range []string{`"code":"client_outdated"`, `"reason":"below_minimum"`, `"have":"1.3.8"`, `"minimum":"1.4.0"`, `"release_id":42`, `"client_update":{`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body has no %s: %s", want, body)
		}
	}
	if resp.Header.Get("Retry-After") != "" {
		t.Fatal("a 426 has no Retry-After")
	}
	if resp, body, proxied := gw.call(t, http.MethodPost, "/api/player/session/party/ready", gw.playerTok, ""); resp.StatusCode != http.StatusUpgradeRequired || proxied || !strings.Contains(body, `"reason":"missing_version"`) {
		t.Fatalf("no header: %d %s", resp.StatusCode, body)
	}
	if _, _, proxied := gw.call(t, http.MethodPost, "/api/player/session/party/ready", gw.playerTok, "1.4.0"); !proxied {
		t.Fatal("a current build was stopped")
	}
}

// TestGateMiddlewareNoKeysChangeNothing is R69: with both keys off a hard window and a
// dead build reach the upstream with no header added.
func TestGateMiddlewareNoKeysChangeNothing(t *testing.T) {
	gw := gatedGW(t, "off", "off", snapshotBody("hard", true, ""))
	resp, body, proxied := gw.call(t, http.MethodPost, "/api/player/session/party/leave", gw.playerTok, "1.0.0")
	if resp.StatusCode != http.StatusOK || !proxied {
		t.Fatalf("status %d proxied %v: %s", resp.StatusCode, proxied, body)
	}
	if resp.Header.Get(enforcer.HeaderMaintenance) != "" {
		t.Fatalf("headers %v", resp.Header)
	}
}

// TestGateMiddlewareUnconfiguredGatewayIsTheOldGateway: no GATE_* at all, as a deployment
// that has not taken this release, and every route still serves.
func TestGateMiddlewareUnconfiguredGatewayIsTheOldGateway(t *testing.T) {
	gw := buildTestGW(t, nil)
	if resp, body, proxied := gw.call(t, http.MethodPost, "/api/player/session/party/leave", gw.playerTok, ""); !proxied {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
}

// TestGateMiddlewareUnarmedAllowsAndServesPatch is §15's cold start: ops never answers,
// so the gate allows, and the manifest does not depend on it (R36).
func TestGateMiddlewareUnarmedAllowsAndServesPatch(t *testing.T) {
	key := filepath.Join(t.TempDir(), "ops_gateway.key")
	if err := os.WriteFile(key, []byte("test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gw := buildTestGW(t, map[string]string{
		"GATE_SNAPSHOT_URL": "http://127.0.0.1:1/internal/ops/snapshot", "GATE_SERVICE_KEY_PATH": key,
		"GATE_ENFORCE_CLIENT_VERSION": "enforce", "GATE_ENFORCE_MAINTENANCE": "enforce",
	})
	if resp, body, proxied := gw.call(t, http.MethodPost, "/api/player/session/party/leave", gw.playerTok, ""); !proxied {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if resp, body, proxied := gw.call(t, http.MethodGet, "/patch/v1/live/manifest", "", ""); !proxied {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
}

// TestVerifyClassesRefusesToStart is R26: forgetting a class stops the process, and a name
// outside the registry does too.
func TestVerifyClassesRefusesToStart(t *testing.T) {
	if err := verifyClasses(router.BuildRoutes()); err != nil {
		t.Fatalf("the real table: %v", err)
	}
	for name, class := range map[string]string{"no class": "", "unknown class": "session.writes"} {
		routes := []router.Route{{Method: "GET", Pattern: "/x", Class: class}}
		if err := verifyClasses(routes); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
