package server_test

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/server"
	"github.com/otomo-live/otomo/services/auth/internal/servicekey"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/testdb"
)

func randomKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func getWithKey(t *testing.T, url string, key []byte) (int, string, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if key != nil {
		req.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString(key))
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
	return resp.StatusCode, env.Error.Code, raw
}

// design/21 §9: Session reads a player's linked accounts from Auth's internal
// API with auth_session.key. Without a key, or with any other key, the answer is 401 and
// nothing is read; with it, the account's bindings come back in the player route's shape,
// with the safe hint and never a device external_id. An unknown account is an empty list
// and an id that is not a UUID is 400. The route is not on the public listener.
func TestInternalAPIListsLinkedAccountsForSession(t *testing.T) {
	db, ctx := testdb.Open(t)
	sessionKey := randomKey(t)
	cfg := serverTestConfig()
	cfg.InternalAddr = "127.0.0.1:0"
	h := newHarnessWith(t, cfg, server.Deps{
		Identities:  db,
		Pepper:      testPepper(t),
		ServiceKeys: servicekey.FromBytes(map[servicekey.Role][]byte{servicekey.RoleSession: sessionKey}),
	})
	addr := h.server.InternalAPIAddr()
	if addr == nil {
		t.Fatal("the internal API listener did not start")
	}
	base := "http://" + addr.String()

	device := "hmac2:" + newDeviceID(t)
	account, _, err := db.FindOrCreateAccount(ctx, "device", device)
	if err != nil {
		t.Fatal(err)
	}
	steamID := randomSteamID(t)
	if out, err := db.LinkIdentity(ctx, store.LinkInput{AccountID: account, Method: "steam", ExternalID: steamID, DisplayHint: steamID}); err != nil || out != store.LinkAdded {
		t.Fatalf("link = %v %v", out, err)
	}
	path := "/internal/auth/accounts/" + account + "/identities"

	for name, key := range map[string][]byte{"no key": nil, "an unknown key": randomKey(t)} {
		if status, code, _ := getWithKey(t, base+path, key); status != http.StatusUnauthorized || code != "unauthorized" {
			t.Errorf("%s = %d %s, want 401 unauthorized", name, status, code)
		}
	}

	status, _, raw := getWithKey(t, base+path, sessionKey)
	if status != http.StatusOK {
		t.Fatalf("with Session's key = %d %s", status, raw)
	}
	var body struct {
		SchemaVersion int    `json:"schema_version"`
		AccountID     string `json:"account_id"`
		Identities    []struct {
			Method      string  `json:"method"`
			LinkedAt    string  `json:"linked_at"`
			LastLoginAt *string `json:"last_login_at"`
			DisplayHint *string `json:"display_hint"`
		} `json:"identities"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body.SchemaVersion != 1 || body.AccountID != account || len(body.Identities) != 2 ||
		body.Identities[0].Method != "device" || body.Identities[0].DisplayHint != nil ||
		body.Identities[1].Method != "steam" || body.Identities[1].DisplayHint == nil || *body.Identities[1].DisplayHint != steamID {
		t.Errorf("body = %s", raw)
	}
	if strings.Contains(string(raw), device) || strings.Contains(string(raw), "external_id") {
		t.Errorf("the answer carries a device external_id: %s", raw)
	}
	if _, err := time.Parse(time.RFC3339, body.Identities[0].LinkedAt); err != nil {
		t.Errorf("linked_at %q is not RFC 3339", body.Identities[0].LinkedAt)
	}

	if status, _, raw := getWithKey(t, base+"/internal/auth/accounts/00000000-0000-4000-8000-000000000000/identities", sessionKey); status != http.StatusOK ||
		!strings.Contains(string(raw), `"identities":[]`) {
		t.Errorf("an unknown account = %d %s, want 200 with an empty list", status, raw)
	}
	if status, code, _ := getWithKey(t, base+"/internal/auth/accounts/not-a-uuid/identities", sessionKey); status != http.StatusBadRequest || code != "validation_failed" {
		t.Errorf("a malformed id = %d %s, want 400 validation_failed", status, code)
	}
	if status, _, _ := getWithKey(t, h.public+path, sessionKey); status != http.StatusNotFound {
		t.Errorf("the route on the public listener = %d, want 404", status)
	}
}

// A server with no service keys starts no internal API listener: the read is simply not
// there, and the rest of Auth is unaffected.
func TestInternalAPIIsOffWithoutKeys(t *testing.T) {
	cfg := serverTestConfig()
	cfg.InternalAddr = "127.0.0.1:0"
	h := newHarnessWith(t, cfg, server.Deps{Pepper: testPepper(t)})
	if addr := h.server.InternalAPIAddr(); addr != nil {
		t.Errorf("an internal API listener started at %s with no keys", addr)
	}
	if status, _, _ := get(t, h.metrics+"/healthz"); status != http.StatusOK {
		t.Errorf("/healthz = %d", status)
	}
}
