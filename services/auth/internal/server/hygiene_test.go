package server_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/testdb"
)

// TestLogsNeverCarryDeviceIDsOrTokens is AU-6's log-hygiene criterion against a real
// server and Postgres: a login with a known device ID, a second login, a refresh, a
// replayed refresh token (the warn-level reuse line), a logout and a refused body all
// happen, and then every log line is searched for the device ID and every token
// issued. None may appear. It also checks auth_logins_total and auth_refresh_total
// counted each step.
func TestLogsNeverCarryDeviceIDsOrTokens(t *testing.T) {
	e := newE2E(t)

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	device := base64.RawURLEncoding.EncodeToString(raw)
	login := `{"device_id":"` + device + `"}`

	first, _ := e.ok(t, "/auth/anonymous", login)
	second, _ := e.ok(t, "/auth/anonymous", login)
	rotated, _ := e.ok(t, "/auth/refresh", refreshBody(second.RefreshToken))
	e.expect(t, "/auth/refresh", refreshBody(second.RefreshToken), http.StatusUnauthorized, "invalid_token") // reuse
	e.expect(t, "/auth/logout", refreshBody(first.RefreshToken), http.StatusNoContent, "")
	e.expect(t, "/auth/refresh", refreshBody(first.RefreshToken), http.StatusUnauthorized, "invalid_token") // revoked
	// A refused device_id is still a credential; its refusal is logged with the length
	// and the failed check, and the value must not be echoed into a log either. The
	// device ID plus a character the contract doesn't allow fails the length check.
	e.expect(t, "/auth/anonymous", `{"device_id":"`+device+`!"}`, http.StatusBadRequest, "invalid_device_id")

	logs := e.h.logs.String()
	if !strings.Contains(logs, "refresh_token_reuse") {
		t.Fatalf("the reuse was not logged, so this test is not looking at the right lines:\n%s", logs)
	}
	// 01-auth R12: the pepper, and the external_id it derives, in every form a log
	// call could plausibly have printed them.
	pepperKey := []byte("0123456789abcdef0123456789abcdef") // testPepper
	mac := hmac.New(sha256.New, pepperKey)
	mac.Write([]byte("device:" + device))
	externalHMAC := hex.EncodeToString(mac.Sum(nil))
	legacy := sha256.Sum256([]byte(device))
	secrets := map[string]string{
		"pepper":                      string(pepperKey),
		"pepper (hex)":                hex.EncodeToString(pepperKey),
		"pepper (base64)":             base64.StdEncoding.EncodeToString(pepperKey),
		"external_id":                 "hmac2:" + externalHMAC,
		"external_id's HMAC":          externalHMAC,
		"legacy SHA-256 of the id":    hex.EncodeToString(legacy[:]),
		"device_id":                   device,
		"first access token":          first.AccessToken,
		"first refresh token":         first.RefreshToken,
		"second access token":         second.AccessToken,
		"second refresh token":        second.RefreshToken,
		"rotated access token":        rotated.AccessToken,
		"rotated refresh token":       rotated.RefreshToken,
		"a token's signature segment": first.AccessToken[strings.LastIndexByte(first.AccessToken, '.')+1:],
	}
	for name, secret := range secrets {
		if strings.Contains(logs, secret) {
			t.Errorf("the logs contain the %s", name)
		}
	}

	resp, err := http.Get(e.h.metrics + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, want := range []string{
		`auth_logins_total{new_account="true",result="ok"} 1`,
		`auth_logins_total{new_account="false",result="ok"} 1`,
		`auth_logins_total{new_account="false",result="invalid"} 1`,
		`auth_refresh_total{result="ok"} 1`,
		`auth_refresh_total{result="reuse_detected"} 1`,
		`auth_refresh_total{result="revoked"} 1`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("/metrics has no %s", want)
		}
	}
	for name, secret := range secrets {
		if strings.Contains(string(body), secret) {
			t.Errorf("/metrics contains the %s", name)
		}
	}
}

// send makes one request as the trusted proxy forwarding for client, with a User-Agent
// and a request ID, and returns the status and body.
func (e *e2e) send(t *testing.T, method, path, body, bearer, client, userAgent, requestID string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, e.h.public+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", client)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Request-Id", requestID)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// 01-auth R12 for everything the auth hardening added: the session and erasure routes, the quota
// refusal, the raced refresh and the auth_login_event row. A run of all of them from a
// known client address and User-Agent leaves neither, nor their HMACs, nor any token,
// device_id, external_id or pepper, in the logs, in /metrics or in any response body.
// The audit row holds the HMACs, and only them.
func TestTheLifecycleRoutesAndTheAuditKeepNoSecrets(t *testing.T) {
	e := newE2EWith(t, func(c *config.Config) {
		c.RefreshReuseGrace = 30 * time.Second
		c.CreateQuotaPerIPHour = 1
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}
	})
	r := make([]byte, 34)
	if _, err := rand.Read(r); err != nil {
		t.Fatal(err)
	}
	client := fmt.Sprintf("198.18.%d.%d", r[0], r[1])
	userAgent := "otomo-sdk-hygiene/" + hex.EncodeToString(r[2:10])
	device := base64.RawURLEncoding.EncodeToString(r[2:])
	other := newDeviceID(t)
	run := hex.EncodeToString(r[10:18])
	reqID := func(step string) string { return "hygiene-" + run + "-" + step }

	var bodies []string
	call := func(step, method, path, body, bearer string) (int, string) {
		status, raw := e.send(t, method, path, body, bearer, client, userAgent, reqID(step))
		bodies = append(bodies, raw)
		return status, raw
	}
	var login session
	status, raw := call("login", http.MethodPost, "/auth/anonymous", `{"device_id":"`+device+`"}`, "")
	if status != http.StatusOK || json.Unmarshal([]byte(raw), &login) != nil {
		t.Fatalf("login = %d %s", status, raw)
	}
	if status, _ := call("quota", http.MethodPost, "/auth/anonymous", `{"device_id":"`+other+`"}`, ""); status != http.StatusTooManyRequests {
		t.Fatalf("second create = %d, want 429", status)
	}
	var next session
	status, raw = call("refresh", http.MethodPost, "/auth/refresh", refreshBody(login.RefreshToken), "")
	if status != http.StatusOK || json.Unmarshal([]byte(raw), &next) != nil {
		t.Fatalf("refresh = %d %s", status, raw)
	}
	call("raced", http.MethodPost, "/auth/refresh", refreshBody(login.RefreshToken), "")
	call("list", http.MethodGet, "/auth/sessions", "", next.AccessToken)
	call("bad-id", http.MethodDelete, "/auth/sessions/"+device, "", next.AccessToken)
	call("bad-bearer", http.MethodGet, "/auth/sessions", "", login.RefreshToken)
	call("revoke-all", http.MethodDelete, "/auth/sessions", "", next.AccessToken)
	if status, _ := call("erase", http.MethodDelete, "/auth/account", "", next.AccessToken); status != http.StatusNoContent {
		t.Fatalf("erase = %d", status)
	}

	pepperKey := []byte("0123456789abcdef0123456789abcdef") // testPepper
	hmacOf := func(namespace, value string) []byte {
		mac := hmac.New(sha256.New, pepperKey)
		mac.Write([]byte(namespace + ":" + value))
		return mac.Sum(nil)
	}
	ipHash, uaHash := hmacOf("ip", client), hmacOf("ua", userAgent)
	sub := e.verify(t, next.AccessToken)
	tombstone := hmacOf("account", sub)
	secrets := map[string]string{
		"client address":       client,
		"User-Agent":           userAgent,
		"ip_hash (hex)":        hex.EncodeToString(ipHash),
		"ip_hash (base64)":     base64.StdEncoding.EncodeToString(ipHash),
		"ip_hash (base64url)":  base64.RawURLEncoding.EncodeToString(ipHash),
		"ua_hash (hex)":        hex.EncodeToString(uaHash),
		"ua_hash (base64)":     base64.StdEncoding.EncodeToString(uaHash),
		"tombstone (hex)":      hex.EncodeToString(tombstone),
		"pepper":               string(pepperKey),
		"pepper (hex)":         hex.EncodeToString(pepperKey),
		"external_id's HMAC":   hex.EncodeToString(hmacOf("device", device)),
		"device_id":            device,
		"second device_id":     other,
		"login access token":   login.AccessToken,
		"login refresh token":  login.RefreshToken,
		"rotated access token": next.AccessToken,
		"rotated refresh":      next.RefreshToken,
	}
	resp, err := http.Get(e.h.metrics + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	metricsBody, _ := io.ReadAll(resp.Body)
	for where, text := range map[string]string{
		"the logs": e.h.logs.String(),
		"/metrics": string(metricsBody),
		// Every body but the login and the refresh, which carry tokens by design.
		"response bodies": bodies[1] + "\n" + strings.Join(bodies[3:], "\n"),
	} {
		for name, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("%s contain the %s", where, name)
			}
		}
	}

	// The audit rows: one per attempt, the HMACs and nothing raw.
	db, ctx := testdb.Open(t)
	rows, err := db.Pool.Query(ctx,
		`SELECT request_id, outcome, ip_hash, ua_hash FROM auth_login_event WHERE request_id LIKE $1 ORDER BY event_id`,
		"hygiene-"+run+"-%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var req, outcome string
		var ip, ua []byte
		if err := rows.Scan(&req, &outcome, &ip, &ua); err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.TrimPrefix(req, "hygiene-"+run+"-")+"="+outcome)
		if !bytes.Equal(ip, ipHash) || !bytes.Equal(ua, uaHash) {
			t.Errorf("%s: the audit row's hashes are not HMAC(pepper, \"ip:\"/\"ua:\" || value)", req)
		}
		if bytes.Contains(ip, []byte(client)) || bytes.Contains(ua, []byte(userAgent)) {
			t.Errorf("%s: the audit row holds a raw value", req)
		}
	}
	if strings.Join(got, " ") != "login=ok quota=quota erase=ok" {
		t.Errorf("audit rows = %v, want the login, the quota refusal and the erasure", got)
	}
}
