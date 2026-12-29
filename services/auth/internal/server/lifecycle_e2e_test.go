package server_test

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/testdb"
	"github.com/otomo-live/otomo/services/auth/internal/token"
)

// do sends method path with a bearer token and returns the status, the error code and
// the body.
func (e *e2e) do(t *testing.T, method, path, access string) (int, string, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, e.h.public+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	return resp.StatusCode, env.Error.Code, raw
}

// metric returns the /metrics line that starts with series, or "".
func (e *e2e) metric(t *testing.T, series string) string {
	t.Helper()
	_, _, body := get(t, e.h.metrics+"/metrics")
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, series+" ") {
			return line
		}
	}
	return ""
}

func sidOf(t *testing.T, access string) string {
	t.Helper()
	claims := &token.Claims{}
	if _, _, err := jwt.NewParser().ParseUnverified(access, claims); err != nil {
		t.Fatal(err)
	}
	return claims.Sid
}

// 01-auth §13 item 8: rotate, then present the spent token again 1 s later. The first
// refresh is 200, the second 401 invalid_token counted as raced, and the successor
// still rotates.
func TestASpentTokenInsideTheGraceWindowEndToEnd(t *testing.T) {
	e := newE2EWith(t, func(c *config.Config) { c.RefreshReuseGrace = 30 * time.Second })
	login, _ := e.ok(t, "/auth/anonymous", `{"device_id":"`+newDeviceID(t)+`"}`)
	next, _ := e.ok(t, "/auth/refresh", refreshBody(login.RefreshToken))
	if sidOf(t, next.AccessToken) != sidOf(t, login.AccessToken) {
		t.Error("the refresh changed sid")
	}

	time.Sleep(time.Second)
	e.expect(t, "/auth/refresh", refreshBody(login.RefreshToken), http.StatusUnauthorized, "invalid_token")
	if got := e.metric(t, `auth_refresh_total{result="raced"}`); got != `auth_refresh_total{result="raced"} 1` {
		t.Errorf("raced counter = %q, want 1", got)
	}
	if got := e.metric(t, `auth_refresh_total{result="reuse_detected"}`); got != `auth_refresh_total{result="reuse_detected"} 0` {
		t.Errorf("a race counted as reuse: %q", got)
	}
	e.ok(t, "/auth/refresh", refreshBody(next.RefreshToken))
}

// 01-auth §13 item 9: with AUTH_REFRESH_REUSE_GRACE=0 the same replay revokes the
// family, counts reuse_detected, and the successor is refused.
func TestAZeroGraceRevokesOnReplayEndToEnd(t *testing.T) {
	e := newE2EWith(t, func(c *config.Config) { c.RefreshReuseGrace = 0 })
	login, _ := e.ok(t, "/auth/anonymous", `{"device_id":"`+newDeviceID(t)+`"}`)
	next, _ := e.ok(t, "/auth/refresh", refreshBody(login.RefreshToken))

	e.expect(t, "/auth/refresh", refreshBody(login.RefreshToken), http.StatusUnauthorized, "invalid_token")
	if got := e.metric(t, `auth_refresh_total{result="reuse_detected"}`); got != `auth_refresh_total{result="reuse_detected"} 1` {
		t.Errorf("reuse counter = %q, want 1", got)
	}
	e.expect(t, "/auth/refresh", refreshBody(next.RefreshToken), http.StatusUnauthorized, "invalid_token")
}

// 01-auth §13 items 10, 11 and 12: two logins list as two sessions, one current, with no
// token or hash in the body; revoking the other one ends its refresh and not the
// caller's; revoking all ends both.
func TestSessionsEndToEnd(t *testing.T) {
	e := newE2E(t)
	device := newDeviceID(t)
	mine, _ := e.ok(t, "/auth/anonymous", `{"device_id":"`+device+`"}`)
	other, _ := e.ok(t, "/auth/anonymous", `{"device_id":"`+device+`"}`)

	status, _, raw := e.do(t, http.MethodGet, "/auth/sessions", mine.AccessToken)
	if status != http.StatusOK {
		t.Fatalf("GET /auth/sessions = %d %s", status, raw)
	}
	var body struct {
		Sessions []struct {
			FamilyID string `json:"family_id"`
			Current  bool   `json:"current"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Sessions) != 2 {
		t.Fatalf("sessions = %s, want two", raw)
	}
	current := 0
	for _, s := range body.Sessions {
		if s.Current {
			current++
			if s.FamilyID != sidOf(t, mine.AccessToken) {
				t.Errorf("current is %s, want the caller's %s", s.FamilyID, sidOf(t, mine.AccessToken))
			}
		}
	}
	if current != 1 {
		t.Errorf("%d current sessions, want 1", current)
	}
	for _, secret := range []string{mine.RefreshToken, other.RefreshToken, mine.AccessToken, device, "hash"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the session list carries %q", secret)
		}
	}

	otherFamily := sidOf(t, other.AccessToken)
	if status, _, raw := e.do(t, http.MethodDelete, "/auth/sessions/"+otherFamily, mine.AccessToken); status != http.StatusNoContent {
		t.Fatalf("DELETE the other session = %d %s", status, raw)
	}
	e.expect(t, "/auth/refresh", refreshBody(other.RefreshToken), http.StatusUnauthorized, "invalid_token")
	rotated, _ := e.ok(t, "/auth/refresh", refreshBody(mine.RefreshToken))

	// A second login's family, then sign out everywhere.
	third, _ := e.ok(t, "/auth/anonymous", `{"device_id":"`+device+`"}`)
	if status, _, raw := e.do(t, http.MethodDelete, "/auth/sessions", rotated.AccessToken); status != http.StatusNoContent {
		t.Fatalf("DELETE /auth/sessions = %d %s", status, raw)
	}
	e.expect(t, "/auth/refresh", refreshBody(rotated.RefreshToken), http.StatusUnauthorized, "invalid_token")
	e.expect(t, "/auth/refresh", refreshBody(third.RefreshToken), http.StatusUnauthorized, "invalid_token")

	// R22: the caller's access token keeps working until exp, so it can still list.
	if status, _, raw := e.do(t, http.MethodGet, "/auth/sessions", rotated.AccessToken); status != http.StatusOK || strings.Contains(string(raw), "family_id") {
		t.Errorf("after revoking all: %d %s, want 200 with no sessions", status, raw)
	}
	if status, code, _ := e.do(t, http.MethodGet, "/auth/sessions", ""); status != http.StatusUnauthorized || code != "missing_token" {
		t.Errorf("no bearer = %d %q, want 401 missing_token", status, code)
	}
}

// 01-auth §13 item 14: DELETE /auth/account is 204; the account's account,
// identity_binding and refresh_token rows are gone; erased_account holds one row; and a
// login with the same device_id gets a different sub. A repeat is still 204.
func TestEraseAccountEndToEnd(t *testing.T) {
	e := newE2E(t)
	device := newDeviceID(t)
	first, sub := e.ok(t, "/auth/anonymous", `{"device_id":"`+device+`"}`)
	e.ok(t, "/auth/anonymous", `{"device_id":"`+device+`"}`)
	db, ctx := testdb.Open(t)
	tombstone := testPepper(t).Derive(pepper.NamespaceAccount, sub)

	for i := range 2 {
		if status, _, raw := e.do(t, http.MethodDelete, "/auth/account", first.AccessToken); status != http.StatusNoContent {
			t.Fatalf("erasure %d = %d %s, want 204", i+1, status, raw)
		}
	}
	for table, query := range map[string]string{
		"account":          `SELECT count(*) FROM account WHERE account_id = $1`,
		"identity_binding": `SELECT count(*) FROM identity_binding WHERE account_id = $1`,
		"refresh_token":    `SELECT count(*) FROM refresh_token WHERE account_id = $1`,
	} {
		var n int
		if err := db.Pool.QueryRow(ctx, query, sub).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%d %s rows left after erasure", n, table)
		}
	}
	var tombstones int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM erased_account WHERE account_hash = $1`, tombstone).Scan(&tombstones); err != nil {
		t.Fatal(err)
	}
	if tombstones != 1 {
		t.Errorf("%d tombstones hold HMAC(pepper, \"account:\" || sub), want 1", tombstones)
	}

	e.expect(t, "/auth/refresh", refreshBody(first.RefreshToken), http.StatusUnauthorized, "invalid_token")
	if _, again := e.ok(t, "/auth/anonymous", `{"device_id":"`+device+`"}`); again == sub {
		t.Errorf("a login after erasure got the erased sub %s", sub)
	}
}

// loginFrom posts a device login as the trusted proxy forwarding for client.
func (e *e2e) loginFrom(t *testing.T, device, client string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.h.public+"/auth/anonymous", strings.NewReader(`{"device_id":"`+device+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", client)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	return resp.StatusCode, env.Error.Code, resp.Header
}

// 01-auth §13 item 13: six creates in an hour from one client address, as named by the
// trusted gateway: the sixth is 429 quota_exceeded with Retry-After, and a login for an
// existing device from the same address in the same window is 200.
func TestTheCreationQuotaEndToEnd(t *testing.T) {
	e := newE2EWith(t, func(c *config.Config) {
		c.CreateQuotaPerIPHour = 5
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}
	})
	// A client address of this run's own: the budget table outlives the test.
	raw := make([]byte, 2)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	client := fmt.Sprintf("198.18.%d.%d", raw[0], raw[1])

	first := newDeviceID(t)
	for i := range 5 {
		device := newDeviceID(t)
		if i == 0 {
			device = first
		}
		if status, code, _ := e.loginFrom(t, device, client); status != http.StatusOK {
			t.Fatalf("create %d = %d %s", i+1, status, code)
		}
	}
	status, code, header := e.loginFrom(t, newDeviceID(t), client)
	if status != http.StatusTooManyRequests || code != "quota_exceeded" {
		t.Fatalf("sixth create = %d %q, want 429 quota_exceeded", status, code)
	}
	if secs, err := strconv.Atoi(header.Get("Retry-After")); err != nil || secs < 1 || secs > 3600 {
		t.Errorf("Retry-After = %q, want 1 to 3600 seconds", header.Get("Retry-After"))
	}
	if status, code, _ := e.loginFrom(t, first, client); status != http.StatusOK {
		t.Errorf("an existing device from the spent address = %d %s, want 200", status, code)
	}
	if got := e.metric(t, `auth_logins_total{new_account="false",result="quota"}`); got != `auth_logins_total{new_account="false",result="quota"} 1` {
		t.Errorf("quota counter = %q, want 1", got)
	}
	// R27: five accounts were created, and neither the refusal nor the find counted.
	if got := e.metric(t, `auth_accounts_created_total{method="device"}`); got != `auth_accounts_created_total{method="device"} 5` {
		t.Errorf("accounts created counter = %q, want 5", got)
	}
}
