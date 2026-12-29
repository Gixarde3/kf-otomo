package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/server"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/token"
	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"
)

// countingLogins is stubLogins that counts logins, so a test can prove a refused build
// never reached account creation.
type countingLogins struct {
	stubLogins
	calls *atomic.Int32
}

func (c countingLogins) Login(ctx context.Context, in store.LoginInput) (store.LoginResult, error) {
	c.calls.Add(1)
	return c.stubLogins.Login(ctx, in)
}

var (
	windowStart = time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)
	windowEnd   = windowStart.Add(30 * time.Minute)
	insideIt    = windowStart.Add(5 * time.Minute)
)

func noWindow() gatepolicy.Maintenance { return gatepolicy.Maintenance{Mode: gatepolicy.ModeOff} }

func hardWindow(blockLogin bool, exempt ...string) gatepolicy.Maintenance {
	s, e := windowStart, windowEnd
	return gatepolicy.Maintenance{Mode: gatepolicy.ModeHard, BlockLogin: blockLogin, StartsAt: &s, EndsAt: &e, ExemptClasses: exempt,
		Notice: gatepolicy.Notice{ID: "ntc_20261021_abc123", Title: map[string]string{"default": "Scheduled maintenance"},
			Message: map[string]string{"default": "We are back soon."}}}
}

// gateHarness builds the server with a real enforcer holding snapshot. A nil snapshot is
// an enforcer that has never had one.
func gateHarness(t *testing.T, version clientgate.Mode, maintenance enforcer.MaintenanceMode, snapshot *gatepolicy.Snapshot, logins *atomic.Int32) *harness {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := enforcer.New(enforcer.Settings{ClientVersion: version, Maintenance: maintenance},
		enforcer.Deps{Now: func() time.Time { return insideIt }})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot != nil {
		gate.Set(*snapshot)
	}
	return newHarnessWith(t, serverTestConfig(), server.Deps{
		Logins:  countingLogins{stubLogins{id: uuid.New().String()}, logins},
		Refresh: stubRefresh{},
		Pepper:  testPepper(t),
		Signer: &token.Signer{Kid: "test", PrivateKey: priv, Issuer: "https://auth.otomo.internal",
			Audience: "otomo:player", TTL: 15 * time.Minute},
		Gate: gate,
	})
}

func postWithVersion(t *testing.T, url, body, version, platform string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if version != "" {
		req.Header.Set(clientgate.HeaderVersion, version)
	}
	if platform != "" {
		req.Header.Set(clientgate.HeaderPlatform, platform)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func authGate(t *testing.T, m gatepolicy.Maintenance) *gatepolicy.Snapshot {
	t.Helper()
	cu, fe := clientgate.Validate(json.RawMessage(`{"latest_version":"2.1.0","min_version":{"default":"2.0.0"},
		"launcher":"steam","action":{"type":"steam"},"message":{"default":"Update in Steam."},
		"support_url":null,"store_links":{},"steam_appid":480}`))
	if fe != nil {
		t.Fatal(fe)
	}
	return &gatepolicy.Snapshot{Schema: 1, Revision: 812, Maintenance: m, Update: gatepolicy.Update{
		Channels: map[string]gatepolicy.Channel{"live": {ReleaseID: 9, MinClientVersion: "2.0.0", ClientUpdate: cu}}}}
}

// TestLoginGateRefusesAnOldBuildBeforeTheAccount is the update gate at Auth (02-ops-gates R37):
// an old build gets 426 client_outdated at login with the gate in details, and the login
// store is never called, so it mints neither an account nor a token. A current build
// logs in as before, and refresh runs the same check.
func TestLoginGateRefusesAnOldBuildBeforeTheAccount(t *testing.T) {
	var calls atomic.Int32
	h := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, authGate(t, noWindow()), &calls)
	body := `{"device_id":"` + newDeviceID(t) + `"}`

	status, out := postWithVersion(t, h.public+"/auth/anonymous", body, "1.9.9", "windows")
	if status != http.StatusUpgradeRequired {
		t.Fatalf("old build login = %d %v, want 426", status, out)
	}
	e := out["error"].(map[string]any)
	d := e["details"].(map[string]any)
	cu := d["client_update"].(map[string]any)
	if e["code"] != "client_outdated" || e["message"] != "Update in Steam." || d["minimum"] != "2.0.0" ||
		cu["steam_appid"] != float64(480) || cu["action"].(map[string]any)["type"] != "steam" {
		t.Fatalf("426 body = %v", out)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("a refused build reached the login store %d times", n)
	}

	if status, out := postWithVersion(t, h.public+"/auth/anonymous", body, "2.0.0", "windows"); status != http.StatusOK || out["refresh_token"] == nil {
		t.Fatalf("current build login = %d %v, want 200 with tokens", status, out)
	}
	if status, _ := postWithVersion(t, h.public+"/auth/anonymous", body, "", "windows"); status != http.StatusUpgradeRequired {
		t.Fatalf("login without a version header in enforce = %d, want 426", status)
	}
	refresh := `{"refresh_token":"` + strings.Repeat("A", 43) + `"}`
	if status, _ := postWithVersion(t, h.public+"/auth/refresh", refresh, "1.0.0", ""); status != http.StatusUpgradeRequired {
		t.Fatalf("old build refresh = %d, want 426", status)
	}
	if status, _ := postWithVersion(t, h.public+"/auth/refresh", refresh, "2.0.0", ""); status != http.StatusUnauthorized {
		t.Fatalf("current build refresh with an unknown token = %d, want it to reach the handler (401)", status)
	}
	if status, _ := postWithVersion(t, h.public+"/auth/logout", refresh, "1.0.0", ""); status != http.StatusNoContent {
		t.Fatalf("logout is not gated: %d", status)
	}
}

// warn and off let an old build log in; an unarmed gate passes everyone.
func TestLoginGateModes(t *testing.T) {
	for name, c := range map[string]struct {
		mode     clientgate.Mode
		snapshot *gatepolicy.Snapshot
	}{
		"warn":    {clientgate.ModeWarn, authGate(t, noWindow())},
		"off":     {clientgate.ModeOff, authGate(t, noWindow())},
		"unarmed": {clientgate.ModeEnforce, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			h := gateHarness(t, c.mode, enforcer.MaintenanceEnforce, c.snapshot, &calls)
			if status, out := postWithVersion(t, h.public+"/auth/anonymous", `{"device_id":"`+newDeviceID(t)+`"}`, "0.0.1", ""); status != http.StatusOK {
				t.Fatalf("login = %d %v, want 200", status, out)
			}
		})
	}
}

var gateRequestID = regexp.MustCompile(`"request_id":"[^"]+"`)

// TestLoginGateBlockLoginRefusesADirectCall is the bypass test on Auth (R37,
// R22): a login that skips the gateway in a block_login window is refused with the bytes
// the gateway sends, and neither an account nor a token is made. The text is the one the
// gateway's and Session's tests compare against.
func TestLoginGateBlockLoginRefusesADirectCall(t *testing.T) {
	var calls atomic.Int32
	h := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, authGate(t, hardWindow(true)), &calls)
	req, _ := http.NewRequest(http.MethodPost, h.public+"/auth/anonymous", strings.NewReader(`{"device_id":"`+newDeviceID(t)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(clientgate.HeaderVersion, "2.0.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	want := `{"error":{"code":"maintenance","message":"We are back soon.","request_id":"X","details":{"notice_id":"ntc_20261021_abc123",` +
		`"title":{"default":"Scheduled maintenance"},"message":{"default":"We are back soon."},` +
		`"starts_at":"2026-10-21T09:00:00Z","ends_at":"2026-10-21T09:30:00Z","retry_after":60,"snapshot_revision":812}}}` + "\n"
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "60" {
		t.Fatalf("status %d headers %v: %s", resp.StatusCode, resp.Header, raw)
	}
	if got := gateRequestID.ReplaceAllString(string(raw), `"request_id":"X"`); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("a refused login reached the store %d times", n)
	}
}

// TestLoginGateFollowsBlockLogin is R22: without block_login a hard window lets a player
// log in to read the notice, and an exemption does not outrank block_login.
func TestLoginGateFollowsBlockLogin(t *testing.T) {
	for name, c := range map[string]struct {
		m    gatepolicy.Maintenance
		want int
	}{
		"hard window, login open":  {hardWindow(false), http.StatusOK},
		"block_login":              {hardWindow(true), http.StatusServiceUnavailable},
		"block_login beats exempt": {hardWindow(true, "auth.login"), http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			h := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, authGate(t, c.m), &calls)
			if status, out := postWithVersion(t, h.public+"/auth/anonymous", `{"device_id":"`+newDeviceID(t)+`"}`, "2.0.0", ""); status != c.want {
				t.Fatalf("login = %d %v, want %d", status, out, c.want)
			}
		})
	}
}

// TestLoginGateLeavesTheRefreshOpen is R22 and R37: a player in a match keeps a working
// token through a block_login window, and the update check still applies to a refresh.
func TestLoginGateLeavesTheRefreshOpen(t *testing.T) {
	var calls atomic.Int32
	h := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, authGate(t, hardWindow(true)), &calls)
	refresh := `{"refresh_token":"` + strings.Repeat("A", 43) + `"}`
	if status, out := postWithVersion(t, h.public+"/auth/refresh", refresh, "2.0.0", ""); status != http.StatusUnauthorized {
		t.Fatalf("refresh in a window = %d %v, want it to reach the handler (401)", status, out)
	}
	if status, out := postWithVersion(t, h.public+"/auth/refresh", refresh, "1.0.0", ""); status != http.StatusUpgradeRequired {
		t.Fatalf("old build refresh in a window = %d %v, want 426", status, out)
	}
}

// TestLoginGateKeysOffChangeNothing is R69 on Auth.
func TestLoginGateKeysOffChangeNothing(t *testing.T) {
	var calls atomic.Int32
	h := gateHarness(t, clientgate.ModeOff, enforcer.MaintenanceOff, authGate(t, hardWindow(true)), &calls)
	if status, out := postWithVersion(t, h.public+"/auth/anonymous", `{"device_id":"`+newDeviceID(t)+`"}`, "0.0.1", ""); status != http.StatusOK {
		t.Fatalf("login = %d %v, want 200", status, out)
	}
}

type emptyJWKS struct{}

func (emptyJWKS) Bytes() []byte { return []byte(`{"keys":[]}`) }

type countingEraser struct{ calls *atomic.Int32 }

func (c countingEraser) EraseAccount(context.Context, string, []byte, store.LoginEvent) (bool, error) {
	c.calls.Add(1)
	return true, nil
}

// TestLoginGateClosesErasureWithTheService: erasure changes a player's state, so a direct
// call in a hard window is refused before the token is read, and the same call with no
// window reaches the route, which then asks for a token.
func TestLoginGateClosesErasureWithTheService(t *testing.T) {
	for name, c := range map[string]struct {
		m    gatepolicy.Maintenance
		want int
	}{
		"hard window": {hardWindow(false), http.StatusServiceUnavailable},
		"no window":   {noWindow(), http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			var erased atomic.Int32
			gate, err := enforcer.New(enforcer.Settings{ClientVersion: clientgate.ModeEnforce, Maintenance: enforcer.MaintenanceEnforce},
				enforcer.Deps{Now: func() time.Time { return insideIt }})
			if err != nil {
				t.Fatal(err)
			}
			gate.Set(*authGate(t, c.m))
			h := newHarnessWith(t, serverTestConfig(), server.Deps{JWKS: emptyJWKS{}, Pepper: testPepper(t),
				Accounts: countingEraser{&erased}, Gate: gate})
			req, _ := http.NewRequest(http.MethodDelete, h.public+"/auth/account", nil)
			req.Header.Set(clientgate.HeaderVersion, "2.0.0")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != c.want || erased.Load() != 0 {
				t.Fatalf("status %d, want %d; erased %d", resp.StatusCode, c.want, erased.Load())
			}
		})
	}
}

// TestLoginGateRunsNoCheckOnLogoutOrJWKS: services fetch the JWKS with no client headers,
// so a gate there would take down verification, and logout stays open in every window.
func TestLoginGateRunsNoCheckOnLogoutOrJWKS(t *testing.T) {
	var calls atomic.Int32
	h := gateHarness(t, clientgate.ModeEnforce, enforcer.MaintenanceEnforce, authGate(t, hardWindow(true)), &calls)
	refresh := `{"refresh_token":"` + strings.Repeat("A", 43) + `"}`
	if status, out := postWithVersion(t, h.public+"/auth/logout", refresh, "", ""); status != http.StatusNoContent {
		t.Fatalf("logout in a window = %d %v, want 204", status, out)
	}
	resp, err := http.Get(h.public + "/.well-known/jwks.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUpgradeRequired || resp.StatusCode == http.StatusServiceUnavailable {
		t.Fatalf("jwks = %d", resp.StatusCode)
	}
}
