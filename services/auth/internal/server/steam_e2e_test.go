package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/server"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/testdb"
	"github.com/otomo-live/otomo/services/auth/internal/token"
)

// Steam sign-in and linking end to end, against a real Postgres and a fake
// Steam Web API (an httptest server). Nothing here talks to Steam: live sign-in needs a
// Steamworks publisher key (design/21 §3.1).

const (
	e2eSteamAppID    = "480"
	e2eSteamIdentity = "otomo-auth"
	e2eSteamKey      = "E2E-PUBLISHER-KEY-0123456789"
)

// e2eSteam is a fake AuthenticateUserTicket. A ticket it was told about answers with its
// SteamID, but only when the request carries the app id, identity and key Steam expects,
// as Steam would; anything else is Steam's error body. down makes it a 503.
type e2eSteam struct {
	mu      sync.Mutex
	tickets map[string]string
	down    bool
	calls   int
}

func (f *e2eSteam) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	steamID, known := f.tickets[q.Get("ticket")]
	if !known || q.Get("appid") != e2eSteamAppID || q.Get("identity") != e2eSteamIdentity || q.Get("key") != e2eSteamKey {
		_, _ = io.WriteString(w, `{"response":{"error":{"errorcode":101,"errordesc":"Invalid ticket"}}}`)
		return
	}
	_, _ = fmt.Fprintf(w, `{"response":{"params":{"result":"OK","steamid":%q,"ownersteamid":%q,"vacbanned":false,"publisherbanned":false}}}`, steamID, steamID)
}

// ticket mints a new ticket for steamID.
func (f *e2eSteam) ticket(t *testing.T, steamID string) string {
	t.Helper()
	raw := make([]byte, 120)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	tk := hex.EncodeToString(raw)
	f.mu.Lock()
	f.tickets[tk] = steamID
	f.mu.Unlock()
	return tk
}

func (f *e2eSteam) setDown(down bool) {
	f.mu.Lock()
	f.down = down
	f.mu.Unlock()
}

func (f *e2eSteam) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func randomSteamID(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 10)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	id := []byte("7656119")
	for _, b := range raw {
		id = append(id, '0'+b%10)
	}
	return string(id)
}

type steamE2E struct {
	h     *harness
	steam *e2eSteam
	db    *store.DB
}

// newSteamE2E is a real server on the test database, wired as auth.go wires a
// deployment with Steam configured, the Steam provider pointed at the fake. Requests
// come through the trusted proxy (127.0.0.1), so each test picks its client address.
// mutateCfg and mutateSteam, when set, change the server config and the provider
// settings first.
func newSteamE2E(t *testing.T, mutateCfg func(*config.Config), mutateSteam func(*identity.SteamSettings)) *steamE2E {
	t.Helper()
	db, ctx := testdb.Open(t)
	pub, priv, err := token.Generate()
	if err != nil {
		t.Fatal(err)
	}
	kid := "steam-e2e-" + uuid.New().String()
	if err := db.InsertSigningKey(ctx, kid, pub); err != nil {
		t.Fatal(err)
	}
	active, err := db.ListActiveSigningKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]token.PublicKey, 0, len(active))
	for _, k := range active {
		keys = append(keys, token.PublicKey{Kid: k.Kid, Key: ed25519.PublicKey(k.PublicKey)})
	}
	raw, err := token.BuildJWKS(keys)
	if err != nil {
		t.Fatal(err)
	}
	jwks := &token.JWKSCache{}
	jwks.Swap(raw)

	fake := &e2eSteam{tickets: map[string]string{}}
	api := httptest.NewServer(fake)
	t.Cleanup(api.Close)

	cfg := serverTestConfig()
	cfg.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}
	settings := identity.SteamSettings{
		APIURL: api.URL, AppID: e2eSteamAppID, Key: e2eSteamKey, Identity: e2eSteamIdentity,
		Timeout: 2 * time.Second, ReplayWindow: time.Hour,
	}
	if mutateSteam != nil {
		mutateSteam(&settings)
	}
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	h := newHarnessWith(t, cfg, server.Deps{
		JWKS: jwks,
		Signer: &token.Signer{Kid: kid, PrivateKey: priv, Issuer: "https://auth.otomo.internal",
			Audience: "otomo:player", TTL: 15 * time.Minute},
		Logins: db, Refresh: db, Sessions: db, Accounts: db, Identities: db,
		Steam:  identity.NewSteam(settings, nil, log),
		Pepper: testPepper(t), Ready: db.Ready, Logger: log,
	})
	h.logs = logs
	return &steamE2E{h: h, steam: fake, db: db}
}

// do sends one request from client and returns the status, the error code and the body.
func (e *steamE2E) do(t *testing.T, method, path, body, bearer, client string) (int, string, []byte) {
	t.Helper()
	status, _, code, raw := e.doHeaders(t, method, path, body, bearer, client)
	return status, code, raw
}

func (e *steamE2E) doHeaders(t *testing.T, method, path, body, bearer, client string) (int, http.Header, string, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, e.h.public+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", client)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	return resp.StatusCode, resp.Header, env.Error.Code, raw
}

// login signs in through path and returns the tokens and the token's subject.
func (e *steamE2E) login(t *testing.T, path, body, client string) (session, string) {
	t.Helper()
	status, code, raw := e.do(t, http.MethodPost, path, body, "", client)
	if status != http.StatusOK {
		t.Fatalf("POST %s = %d %s %s", path, status, code, raw)
	}
	var s session
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s, subjectOf(t, s.AccessToken)
}

// subjectOf reads sub from a token this test's server just signed. The signature is
// the verifier's business; here only the claim is wanted.
func subjectOf(t *testing.T, access string) string {
	t.Helper()
	parts := strings.Split(access, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %d parts", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	return claims.Sub
}

func (e *steamE2E) deviceLogin(t *testing.T, client string) (session, string) {
	t.Helper()
	return e.login(t, "/auth/anonymous", `{"device_id":"`+newDeviceID(t)+`"}`, client)
}

func steamBody(ticket string) string { return `{"ticket":"` + ticket + `"}` }

func randomClient() string {
	raw := make([]byte, 2)
	_, _ = rand.Read(raw)
	return fmt.Sprintf("198.51.%d.%d", raw[0], raw[1])
}

type identitiesBody struct {
	SchemaVersion int `json:"schema_version"`
	Identities    []struct {
		Method      string  `json:"method"`
		LinkedAt    string  `json:"linked_at"`
		LastLoginAt *string `json:"last_login_at"`
		DisplayHint *string `json:"display_hint"`
	} `json:"identities"`
}

func (b identitiesBody) methods() string {
	var m []string
	for _, id := range b.Identities {
		m = append(m, id.Method)
	}
	return strings.Join(m, ",")
}

func (e *steamE2E) identities(t *testing.T, bearer string) identitiesBody {
	t.Helper()
	status, code, raw := e.do(t, http.MethodGet, "/auth/identities", "", bearer, randomClient())
	if status != http.StatusOK {
		t.Fatalf("GET /auth/identities = %d %s", status, code)
	}
	var out identitiesBody
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *steamE2E) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.Pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (e *steamE2E) metrics(t *testing.T) string {
	t.Helper()
	_, _, body := get(t, e.h.metrics+"/metrics")
	return string(body)
}

// A valid ticket creates an account bound to ("steam", steamid) with the SteamID as its
// hint; a second ticket for the same player is the same sub and creates nothing; the
// first ticket again is a replay. auth_logins_total counts the Steam sign-ins with the
// labels it always had, and every attempt is one audit row with method steam.
func TestSteamSignInEndToEnd(t *testing.T) {
	e := newSteamE2E(t, nil, nil)
	steamID := randomSteamID(t)
	first := e.steam.ticket(t, steamID)
	client := randomClient()

	_, sub := e.login(t, "/auth/steam", steamBody(first), client)
	_, again := e.login(t, "/auth/steam", steamBody(e.steam.ticket(t, steamID)), client)
	if again != sub {
		t.Errorf("a second sign-in for one Steam player gave sub %s, want %s", again, sub)
	}
	if status, code, _ := e.do(t, http.MethodPost, "/auth/steam", steamBody(first), "", client); status != 401 || code != "invalid_credential" {
		t.Errorf("a replayed ticket = %d %s, want 401 invalid_credential", status, code)
	}
	if n := e.count(t, `SELECT count(*) FROM identity_binding WHERE method = 'steam' AND external_id = $1 AND account_id = $2 AND display_hint = $1`, steamID, sub); n != 1 {
		t.Errorf("%d bindings for the Steam player with its hint, want 1", n)
	}
	if n := e.count(t, `SELECT count(*) FROM auth_login_event WHERE method = 'steam' AND account_id = $1 AND outcome = 'ok'`, sub); n != 2 {
		t.Errorf("%d ok steam events, want 2", n)
	}
	m := e.metrics(t)
	for _, line := range []string{
		`auth_logins_total{new_account="true",result="ok"} 1`,
		`auth_logins_total{new_account="false",result="ok"} 1`,
		`auth_logins_total{new_account="false",result="invalid"} 1`,
		`auth_accounts_created_total{method="steam"} 1`,
		`auth_provider_checks_total{method="steam",result="ok"} 3`,
		`auth_provider_checks_total{method="steam",result="replayed"} 1`,
	} {
		if !strings.Contains(m, line) {
			t.Errorf("/metrics has no %s", line)
		}
	}
}

// Every refusal design/21 lists for Steam: a ticket Steam does not know, a malformed one, a
// Steam that is down, a ticket minted for another app or another identity (Auth asks
// with its own, so Steam refuses), and Steam not configured, which leaves readiness
// alone. None of them creates an account.
func TestSteamSignInRefusals(t *testing.T) {
	e := newSteamE2E(t, nil, nil)
	client := randomClient()
	// Every SteamID this test mints, so the last check can ask about exactly these: other
	// packages' tests create Steam bindings in the same database at the same time, so a
	// count of all of them is not this test's to read.
	var minted []string
	steamID := func() string { id := randomSteamID(t); minted = append(minted, id); return id }

	if status, code, _ := e.do(t, http.MethodPost, "/auth/steam", steamBody(strings.Repeat("ab", 60)), "", client); status != 401 || code != "invalid_credential" {
		t.Errorf("an unknown ticket = %d %s, want 401 invalid_credential", status, code)
	}
	if status, code, _ := e.do(t, http.MethodPost, "/auth/steam", `{"ticket":"not hex"}`, "", client); status != 400 || code != "validation_failed" {
		t.Errorf("a malformed ticket = %d %s, want 400 validation_failed", status, code)
	}
	e.steam.setDown(true)
	status, header, code, _ := e.doHeaders(t, http.MethodPost, "/auth/steam", steamBody(e.steam.ticket(t, steamID())), "", client)
	if status != 503 || code != "provider_unavailable" || header.Get("Retry-After") != "5" {
		t.Errorf("Steam down = %d %s Retry-After %q, want 503 provider_unavailable, 5", status, code, header.Get("Retry-After"))
	}
	e.steam.setDown(false)
	if n := e.count(t, `SELECT count(*) FROM auth_login_event WHERE method = 'steam' AND outcome = 'error'`); n < 1 {
		t.Error("Steam being down was not audited as an error")
	}

	for name, mutate := range map[string]func(*identity.SteamSettings){
		"a ticket for another app":      func(s *identity.SteamSettings) { s.AppID = "999999" },
		"a ticket for another identity": func(s *identity.SteamSettings) { s.Identity = "another-backend" },
	} {
		w := newSteamE2E(t, nil, mutate)
		if status, code, _ := w.do(t, http.MethodPost, "/auth/steam", steamBody(w.steam.ticket(t, steamID())), "", client); status != 401 || code != "invalid_credential" {
			t.Errorf("%s = %d %s, want 401 invalid_credential", name, status, code)
		}
	}

	off := newSteamE2E(t, nil, func(s *identity.SteamSettings) { s.Key = "" })
	if status, code, _ := off.do(t, http.MethodPost, "/auth/steam", steamBody(strings.Repeat("ab", 60)), "", client); status != 503 || code != "provider_not_configured" {
		t.Errorf("Steam not configured = %d %s, want 503 provider_not_configured", status, code)
	}
	if off.steam.callCount() != 0 {
		t.Error("an unconfigured Steam was called")
	}
	off.h.server.SetReady(true)
	if status, _, _ := get(t, off.h.metrics+"/readyz"); status != http.StatusOK {
		t.Errorf("/readyz with Steam not configured = %d, want 200", status)
	}

	if len(minted) != 3 {
		t.Fatalf("minted %d SteamIDs, want 3", len(minted))
	}
	if n := e.count(t, `SELECT count(*) FROM identity_binding WHERE method = 'steam' AND external_id = ANY($1)`, minted); n != 0 {
		t.Errorf("the refusals created %d Steam bindings", n)
	}
}

// A device account links a Steam identity and keeps its sub; a second
// account presenting the same Steam player is refused with 409 identity_taken, and a
// bad ticket on a link is 422, never a 401 that would sign the player out. Signing in
// with Steam afterwards lands on the device account.
func TestSteamLinkEndToEnd(t *testing.T) {
	e := newSteamE2E(t, nil, nil)
	client := randomClient()
	a, subA := e.deviceLogin(t, client)
	b, _ := e.deviceLogin(t, client)
	steamID := randomSteamID(t)

	status, code, raw := e.do(t, http.MethodPost, "/auth/identities/steam", steamBody(e.steam.ticket(t, steamID)), a.AccessToken, client)
	if status != 200 {
		t.Fatalf("link = %d %s %s", status, code, raw)
	}
	if got := e.identities(t, a.AccessToken); got.methods() != "device,steam" || *got.Identities[1].DisplayHint != steamID || got.Identities[0].DisplayHint != nil {
		t.Errorf("a's identities = %+v", got)
	}
	if status, code, _ := e.do(t, http.MethodPost, "/auth/identities/steam", steamBody(e.steam.ticket(t, steamID)), b.AccessToken, client); status != 409 || code != "identity_taken" {
		t.Errorf("the same Steam player for another account = %d %s, want 409 identity_taken", status, code)
	}
	if status, code, _ := e.do(t, http.MethodPost, "/auth/identities/steam", steamBody(e.steam.ticket(t, randomSteamID(t))), a.AccessToken, client); status != 409 || code != "method_already_linked" {
		t.Errorf("a second Steam identity = %d %s, want 409 method_already_linked", status, code)
	}
	if status, code, _ := e.do(t, http.MethodPost, "/auth/identities/steam", steamBody(strings.Repeat("ab", 60)), b.AccessToken, client); status != 422 || code != "invalid_credential" {
		t.Errorf("a bad ticket on a link = %d %s, want 422 invalid_credential", status, code)
	}
	if status, code, _ := e.do(t, http.MethodPost, "/auth/identities/steam", steamBody(e.steam.ticket(t, steamID)), "", client); status != 401 || code != "missing_token" {
		t.Errorf("a link without a token = %d %s, want 401 missing_token", status, code)
	}
	if _, sub := e.login(t, "/auth/steam", steamBody(e.steam.ticket(t, steamID)), client); sub != subA {
		t.Errorf("signing in with the linked Steam player gave %s, want the device account %s", sub, subA)
	}
	if n := e.count(t, `SELECT count(*) FROM auth_login_event WHERE method = 'link:steam' AND outcome = 'invalid'`); n < 3 {
		t.Errorf("%d refused link events, want at least 3", n)
	}
	if !strings.Contains(e.metrics(t), `auth_identity_changes_total{action="link",method="steam",result="taken"} 1`) {
		t.Error("/metrics did not count the taken link")
	}
}

// A Steam sign-in that creates an account is charged to the creation quota
// exactly like a device login; one that finds an account is not, even with the budget
// spent.
func TestSteamSignInIsChargedOnlyOnCreate(t *testing.T) {
	e := newSteamE2E(t, func(c *config.Config) { c.CreateQuotaPerIPHour = 1 }, nil)
	client := randomClient()
	known := randomSteamID(t)
	e.login(t, "/auth/steam", steamBody(e.steam.ticket(t, known)), client)

	status, header, code, _ := e.doHeaders(t, http.MethodPost, "/auth/steam", steamBody(e.steam.ticket(t, randomSteamID(t))), "", client)
	if status != 429 || code != "quota_exceeded" || header.Get("Retry-After") == "" {
		t.Errorf("a second new Steam account from one address = %d %s, want 429 quota_exceeded with Retry-After", status, code)
	}
	e.login(t, "/auth/steam", steamBody(e.steam.ticket(t, known)), client)
	if !strings.Contains(e.metrics(t), `auth_logins_total{new_account="false",result="quota"} 1`) {
		t.Error("/metrics did not count the quota refusal")
	}
}

// design/21 §5.5 and §5.6: unlinking keeps the caller's session and ends every other;
// the last method cannot be unlinked; after the device is unlinked the same device id
// makes a new account; and the remaining Steam identity still signs in to the account.
func TestUnlinkEndToEnd(t *testing.T) {
	e := newSteamE2E(t, nil, nil)
	client := randomClient()
	deviceID := newDeviceID(t)
	mine, sub := e.login(t, "/auth/anonymous", `{"device_id":"`+deviceID+`"}`, client)
	otherInstall, _ := e.login(t, "/auth/anonymous", `{"device_id":"`+deviceID+`"}`, client)
	steamID := randomSteamID(t)
	if status, code, _ := e.do(t, http.MethodPost, "/auth/identities/steam", steamBody(e.steam.ticket(t, steamID)), mine.AccessToken, client); status != 200 {
		t.Fatalf("link = %d %s", status, code)
	}

	if status, code, _ := e.do(t, http.MethodDelete, "/auth/identities/google", "", mine.AccessToken, client); status != 204 {
		t.Errorf("unlink a method not linked = %d %s, want 204", status, code)
	}
	// design/21 §15: any well-formed method name is accepted, so a provider taken out of
	// configuration leaves no binding a player cannot remove. One the account never had is
	// a quiet no-op; only a name that is not a method name at all is refused.
	if status, code, _ := e.do(t, http.MethodDelete, "/auth/identities/email", "", mine.AccessToken, client); status != 204 {
		t.Errorf("unlink a well-formed method this deployment does not name = %d %s, want 204", status, code)
	}
	for _, bad := range []string{"Email", "e", "sign-in", strings.Repeat("a", 17)} {
		if status, code, _ := e.do(t, http.MethodDelete, "/auth/identities/"+bad, "", mine.AccessToken, client); status != 400 || code != "invalid_method" {
			t.Errorf("unlink %q = %d %s, want 400 invalid_method", bad, status, code)
		}
	}
	if status, code, _ := e.do(t, http.MethodDelete, "/auth/identities/device", "", mine.AccessToken, client); status != 204 {
		t.Fatalf("unlink the device = %d %s, want 204", status, code)
	}
	if status, _, _ := e.do(t, http.MethodPost, "/auth/refresh", refreshBody(mine.RefreshToken), "", client); status != 200 {
		t.Errorf("the caller's own session after the unlink: refresh = %d, want 200", status)
	}
	if status, code, _ := e.do(t, http.MethodPost, "/auth/refresh", refreshBody(otherInstall.RefreshToken), "", client); status != 401 || code != "invalid_token" {
		t.Errorf("the other install's session after the unlink: refresh = %d %s, want 401 invalid_token", status, code)
	}
	if status, code, _ := e.do(t, http.MethodDelete, "/auth/identities/steam", "", mine.AccessToken, client); status != 409 || code != "last_identity" {
		t.Errorf("unlink the last method = %d %s, want 409 last_identity", status, code)
	}
	if _, fresh := e.login(t, "/auth/anonymous", `{"device_id":"`+deviceID+`"}`, client); fresh == sub {
		t.Error("after the device was unlinked, its device id still signed in to the account")
	}
	if _, viaSteam := e.login(t, "/auth/steam", steamBody(e.steam.ticket(t, steamID)), client); viaSteam != sub {
		t.Errorf("Steam sign-in after the unlink gave %s, want %s", viaSteam, sub)
	}
	if n := e.count(t, `SELECT count(*) FROM auth_login_event WHERE account_id = $1 AND method = 'unlink:steam' AND outcome = 'invalid'`, sub); n != 1 {
		t.Errorf("%d refused unlink events, want 1", n)
	}
}
