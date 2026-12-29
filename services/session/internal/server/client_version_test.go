package server

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"
	"github.com/otomo-live/otomo/services/session/internal/config"
)

var (
	windowStart = time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)
	windowEnd   = windowStart.Add(30 * time.Minute)
	insideIt    = windowStart.Add(5 * time.Minute)
)

func noWindow() gatepolicy.Maintenance { return gatepolicy.Maintenance{Mode: gatepolicy.ModeOff} }

func hardWindow(exempt ...string) gatepolicy.Maintenance {
	s, e := windowStart, windowEnd
	return gatepolicy.Maintenance{Mode: gatepolicy.ModeHard, StartsAt: &s, EndsAt: &e, ExemptClasses: exempt,
		Notice: gatepolicy.Notice{ID: "ntc_20261021_abc123", Title: map[string]string{"default": "Scheduled maintenance"},
			Message: map[string]string{"default": "We are back soon."}}}
}

// gateSnapshot is ops's snapshot with one channel's gate and the window m.
func gateSnapshot(t *testing.T, m gatepolicy.Maintenance) *gatepolicy.Snapshot {
	t.Helper()
	cu, fe := clientgate.Validate(json.RawMessage(`{"latest_version":"1.4.2","min_version":{"default":"1.4.0","ios":"1.3.9"},
		"launcher":"custom","action":{"type":"url","url":"https://downloads.example.com/game"},
		"message":{"default":"Update to keep playing."},"support_url":null,"store_links":{},"steam_appid":null}`))
	if fe != nil {
		t.Fatal(fe)
	}
	return &gatepolicy.Snapshot{Schema: 1, Revision: 812, Maintenance: m, Update: gatepolicy.Update{
		Channels: map[string]gatepolicy.Channel{"live": {ReleaseID: 42, MinClientVersion: "1.4.0", ClientUpdate: cu}}}}
}

type gateCall struct {
	path, token, version, platform, release string
}

func (h *harness) send(t *testing.T, c gateCall) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.publicURL+c.path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for k, v := range map[string]string{clientgate.HeaderVersion: c.version, clientgate.HeaderPlatform: c.platform, "X-Otomo-Release": c.release} {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	return resp.StatusCode, body
}

// gateHarness builds the server with a real enforcer holding snapshot. A nil snapshot is
// an enforcer that has never had one.
func gateHarness(t *testing.T, version clientgate.Mode, maintenance enforcer.MaintenanceMode, snapshot *gatepolicy.Snapshot) (*harness, *GateMetrics) {
	t.Helper()
	gm := NewGateMetrics()
	gate, err := enforcer.New(enforcer.Settings{ClientVersion: version, Maintenance: maintenance},
		enforcer.Deps{Metrics: gm, Now: func() time.Time { return insideIt }})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot != nil {
		gate.Set(*snapshot)
	}
	return newHarnessConfig(t, func(*config.Config) {}, func(d *Deps) { d.Gate = gate; d.Release = headAt(42) }), gm
}

// TestOldClientGets426OnPlayerRoutes is the update gate's criterion on Session: an old build
// gets a machine-readable 426 client_outdated on a player route, long-poll included,
// with the gate in error.details; a current build is unaffected; staff routes are exempt.
func TestOldClientGets426OnPlayerRoutes(t *testing.T) {
	h, gm := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, gateSnapshot(t, noWindow()))
	player := h.playerToken(t)

	for _, path := range []string{"/api/player/session/me", "/api/player/session/events"} {
		code, body := h.send(t, gateCall{path: path, token: player, version: "1.3.8", platform: "windows", release: "42"})
		if code != http.StatusUpgradeRequired {
			t.Fatalf("%s old client = %d %v, want 426", path, code, body)
		}
		e := body["error"].(map[string]any)
		d := e["details"].(map[string]any)
		if e["code"] != "client_outdated" || e["message"] != "Update to keep playing." || d["reason"] != "below_minimum" ||
			d["minimum"] != "1.4.0" || d["have"] != "1.3.8" || d["release_id"] != float64(42) || d["client_update"] == nil {
			t.Fatalf("%s 426 body = %v", path, body)
		}
	}
	if code, _ := h.send(t, gateCall{path: "/api/player/session/me", token: player, version: "1.4.0", platform: "windows", release: "42"}); code != http.StatusNotImplemented {
		t.Fatalf("current client = %d, want it to reach the handler (501 here)", code)
	}
	if code, _ := h.send(t, gateCall{path: "/api/player/session/me", token: player, version: "1.3.9", platform: "ios", release: "42"}); code != http.StatusNotImplemented {
		t.Fatalf("ios at its own minimum = %d, want it through", code)
	}
	if code, _ := h.send(t, gateCall{path: "/api/admin/session/audit", token: h.staffToken(t, "viewer"), version: "0.0.1"}); code != http.StatusNotImplemented {
		t.Fatalf("staff route = %d, want it exempt", code)
	}
	if code, _ := h.send(t, gateCall{path: "/api/player/session/me", version: "0.0.1"}); code != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401 before the gate", code)
	}
	if got := testutil.ToFloat64(gm.clientOutdated.WithLabelValues("session", "windows", "unknown")); got != 2 {
		t.Fatalf("gate_client_outdated_total{session,windows} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(gm.clientVersionChecks.WithLabelValues("outdated")); got != 2 {
		t.Fatalf("session_client_version_checks_total{outdated} = %v, want 2", got)
	}
}

// R38: an outdated build is told to update before it is told to re-patch.
func TestUpdateCheckRunsBeforeReleaseCheck(t *testing.T) {
	h, _ := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, gateSnapshot(t, noWindow()))
	code, body := h.send(t, gateCall{path: "/api/player/session/me", token: h.playerToken(t), version: "1.0.0", release: "41"})
	if code != http.StatusUpgradeRequired || body["error"].(map[string]any)["code"] != "client_outdated" {
		t.Fatalf("old build on an old release = %d %v, want 426 client_outdated", code, body)
	}
	code, body = h.send(t, gateCall{path: "/api/player/session/me", token: h.playerToken(t), version: "1.4.0", release: "41"})
	if code != http.StatusConflict || body["error"].(map[string]any)["code"] != "release_outdated" {
		t.Fatalf("current build on an old release = %d %v, want 409 release_outdated", code, body)
	}
}

// A missing version header passes in warn and is refused in enforce (design/23 UG-3);
// off checks nothing; an enforcer with no snapshot passes everyone.
func TestClientVersionGateModes(t *testing.T) {
	gated := gateSnapshot(t, noWindow())
	bare := &gatepolicy.Snapshot{Schema: 1, Revision: 1, Maintenance: noWindow(),
		Update: gatepolicy.Update{Channels: map[string]gatepolicy.Channel{"live": {ReleaseID: 1}}}}
	for _, c := range []struct {
		name     string
		mode     clientgate.Mode
		snapshot *gatepolicy.Snapshot
		version  string
		want     int
	}{
		{"enforce refuses a missing header", clientgate.ModeEnforce, gated, "", http.StatusUpgradeRequired},
		{"warn lets a missing header through", clientgate.ModeWarn, gated, "", http.StatusNotImplemented},
		{"warn lets an old build through", clientgate.ModeWarn, gated, "1.0.0", http.StatusNotImplemented},
		{"off checks nothing", clientgate.ModeOff, gated, "1.0.0", http.StatusNotImplemented},
		{"an unarmed gate passes everyone", clientgate.ModeEnforce, nil, "0.0.1", http.StatusNotImplemented},
		{"a release with no gate is no gate", clientgate.ModeEnforce, bare, "0.0.1", http.StatusNotImplemented},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _ := gateHarness(t, c.mode, enforcer.MaintenanceEnforce, c.snapshot)
			if code, body := h.send(t, gateCall{path: "/api/player/session/me", token: h.playerToken(t), version: c.version, release: "42"}); code != c.want {
				t.Fatalf("status %d %v, want %d", code, body, c.want)
			}
		})
	}
}

// With no gate wired at all, as in every other test of this package, nothing changes.
func TestClientVersionGateAbsentPassesEveryone(t *testing.T) {
	h := newHarnessConfig(t, func(*config.Config) {}, func(d *Deps) { d.Release = headAt(42) })
	if code, body := h.send(t, gateCall{path: "/api/player/session/me", token: h.playerToken(t), version: "0.0.1", release: "42"}); code != http.StatusNotImplemented {
		t.Fatalf("status %d %v", code, body)
	}
}

var gateRequestID = regexp.MustCompile(`"request_id":"[^"]+"`)

func (h *harness) raw(t *testing.T, method, path, token, version string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, h.publicURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Otomo-Release", "42")
	if version != "" {
		req.Header.Set(clientgate.HeaderVersion, version)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// TestDirectCallInAHardWindowGetsTheGatewayBody is the bypass test (R38): a
// request that skips the gateway and calls Session itself is refused, on a read and a
// write alike, with the bytes the gateway sends. The text is the one the gateway's and
// Auth's tests compare against.
func TestDirectCallInAHardWindowGetsTheGatewayBody(t *testing.T) {
	h, _ := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, gateSnapshot(t, hardWindow()))
	want := `{"error":{"code":"maintenance","message":"We are back soon.","request_id":"X","details":{"notice_id":"ntc_20261021_abc123",` +
		`"title":{"default":"Scheduled maintenance"},"message":{"default":"We are back soon."},` +
		`"starts_at":"2026-10-21T09:00:00Z","ends_at":"2026-10-21T09:30:00Z","retry_after":60,"snapshot_revision":812}}}` + "\n"
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/player/session/party/leave"},
		{http.MethodPost, "/api/player/session/party/launch"},
		{http.MethodGet, "/api/player/session/friends"},
		{http.MethodGet, "/api/player/session/me"},
		{http.MethodGet, "/api/player/session/events"},
		{http.MethodPut, "/api/player/session/loadout"},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			resp, body := h.raw(t, c.method, c.path, h.playerToken(t), "1.4.0")
			if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "60" {
				t.Fatalf("status %d headers %v: %s", resp.StatusCode, resp.Header, body)
			}
			if got := gateRequestID.ReplaceAllString(body, `"request_id":"X"`); got != want {
				t.Fatalf("got  %s\nwant %s", got, want)
			}
		})
	}
}

// TestGateOrderMaintenanceThenReleaseCheck is R31 and R38 together: hard maintenance is
// answered before the update check and before the release check, and it comes after the
// token guard.
func TestGateOrderMaintenanceThenReleaseCheck(t *testing.T) {
	h, _ := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, gateSnapshot(t, hardWindow()))
	code, body := h.send(t, gateCall{path: "/api/player/session/me", token: h.playerToken(t), version: "1.0.0", release: "41"})
	if code != http.StatusServiceUnavailable || body["error"].(map[string]any)["code"] != "maintenance" {
		t.Fatalf("got %d %v", code, body)
	}
	if code, _ := h.send(t, gateCall{path: "/api/player/session/me", version: "1.4.0"}); code != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401 before the gate", code)
	}
}

// TestGateExemptClassPassesWithTheNotice is R24 on Session.
func TestGateExemptClassPassesWithTheNotice(t *testing.T) {
	h, _ := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, gateSnapshot(t, hardWindow("session.boot")))
	resp, body := h.raw(t, http.MethodGet, "/api/player/session/me", h.playerToken(t), "1.4.0")
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if resp.Header.Get(enforcer.HeaderMaintenance) != "warning" || resp.Header.Get(enforcer.HeaderNoticeID) != "ntc_20261021_abc123" {
		t.Fatalf("headers %v", resp.Header)
	}
}

// TestGateLeavesStaffRoutesOpen is R31's first rule on Session: staff can reach their
// tools in the window they are running.
func TestGateLeavesStaffRoutesOpen(t *testing.T) {
	h, _ := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, gateSnapshot(t, hardWindow()))
	if code, body := h.send(t, gateCall{path: "/api/admin/session/audit", token: h.staffToken(t, "viewer")}); code != http.StatusNotImplemented {
		t.Fatalf("status %d %v", code, body)
	}
}

// TestGateWithMaintenanceOffChangesNothing is R69 on Session.
func TestGateWithMaintenanceOffChangesNothing(t *testing.T) {
	h, _ := gateHarness(t, clientgate.ModeOff, enforcer.MaintenanceOff, gateSnapshot(t, hardWindow()))
	resp, body := h.raw(t, http.MethodGet, "/api/player/session/me", h.playerToken(t), "0.0.1")
	if resp.StatusCode != http.StatusNotImplemented || resp.Header.Get(enforcer.HeaderMaintenance) != "" {
		t.Fatalf("status %d headers %v: %s", resp.StatusCode, resp.Header, body)
	}
}
