package server_test

import (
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

func deleteWithKey(t *testing.T, url string, key []byte) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, url, nil)
	if key != nil {
		req.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString(key))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

type subjectErase struct {
	SchemaVersion int    `json:"schema_version"`
	Service       string `json:"service"`
	PlayerID      string `json:"player_id"`
	Actions       []struct {
		Table string `json:"table"`
		Rule  string `json:"rule"`
		Rows  int64  `json:"rows"`
	} `json:"actions"`
}

func (e subjectErase) rows(table string) int64 {
	for _, a := range e.Actions {
		if a.Table == table {
			return a.Rows
		}
	}
	return -1
}

// design/41: Session's orchestrator exports and erases one player in Auth with
// auth_session.key. The export carries the account, its bindings, its sessions and its
// sign-in events, and never a token hash, an external id or an address hash. The erasure
// deletes all of it, leaves one erase event and the tombstone, and a repeat is a 200 that
// erased nothing. Another key is refused, and the routes are not on the public listener.
func TestSubjectExportAndEraseForSession(t *testing.T) {
	db, ctx := testdb.Open(t)
	sessionKey := randomKey(t)
	cfg := serverTestConfig()
	cfg.InternalAddr = "127.0.0.1:0"
	h := newHarnessWith(t, cfg, server.Deps{
		Identities:  db,
		Subjects:    db,
		Pepper:      testPepper(t),
		ServiceKeys: servicekey.FromBytes(map[servicekey.Role][]byte{servicekey.RoleSession: sessionKey}),
	})
	base := "http://" + h.server.InternalAPIAddr().String()

	device := "hmac2:" + newDeviceID(t)
	res, err := db.Login(ctx, store.LoginInput{
		Method: "device", ExternalID: device,
		RefreshHash: []byte("subject-refresh-hash-0123456789ab"), RefreshExpiresAt: time.Now().Add(time.Hour),
		Event: store.LoginEvent{Method: "device", Outcome: store.EventOK, IPHash: []byte("iphash-secret"), RequestID: "req-subject"},
	})
	if err != nil {
		t.Fatal(err)
	}
	account := res.AccountID
	steamID := randomSteamID(t)
	if out, err := db.LinkIdentity(ctx, store.LinkInput{AccountID: account, Method: "steam", ExternalID: steamID, DisplayHint: "1234"}); err != nil || out != store.LinkAdded {
		t.Fatalf("link = %v %v", out, err)
	}
	path := "/internal/auth/subjects/" + account

	if status, code, _ := getWithKey(t, base+path, randomKey(t)); status != http.StatusUnauthorized {
		t.Errorf("an unknown key = %d %s, want 401", status, code)
	}
	status, _, raw := getWithKey(t, base+path, sessionKey)
	if status != http.StatusOK {
		t.Fatalf("export = %d %s", status, raw)
	}
	var ex struct {
		SchemaVersion int    `json:"schema_version"`
		Service       string `json:"service"`
		PlayerID      string `json:"player_id"`
		Data          struct {
			Account      []map[string]any `json:"account"`
			Identities   []map[string]any `json:"identities"`
			Sessions     []map[string]any `json:"sessions"`
			SignInEvents []map[string]any `json:"sign_in_events"`
		} `json:"data"`
		Withheld []string `json:"withheld"`
	}
	if err := json.Unmarshal(raw, &ex); err != nil {
		t.Fatal(err)
	}
	if ex.SchemaVersion != 1 || ex.Service != "auth" || ex.PlayerID != account || len(ex.Data.Account) != 1 ||
		len(ex.Data.Identities) != 2 || len(ex.Data.Sessions) != 1 || len(ex.Data.SignInEvents) < 1 || len(ex.Withheld) == 0 {
		t.Errorf("export = %s", raw)
	}
	for _, secret := range []string{device, steamID, "iphash", "token_hash\":"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the export carries %q: %s", secret, raw)
		}
	}

	status, raw = deleteWithKey(t, base+path, sessionKey)
	if status != http.StatusOK {
		t.Fatalf("erase = %d %s", status, raw)
	}
	var first subjectErase
	if err := json.Unmarshal(raw, &first); err != nil {
		t.Fatal(err)
	}
	if first.Service != "auth" || first.rows("account") != 1 || first.rows("identity_binding") != 2 ||
		first.rows("refresh_token") != 1 || first.rows("auth_login_event") < 1 || first.rows("erased_account") != 1 {
		t.Errorf("first erase = %s", raw)
	}
	var left int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM auth_login_event WHERE account_id = $1 AND method <> 'erase'`, account).Scan(&left); err != nil || left != 0 {
		t.Errorf("sign-in events left = %d %v, want 0", left, err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM auth_login_event WHERE account_id = $1 AND method = 'erase'`, account).Scan(&left); err != nil || left != 1 {
		t.Errorf("erase events = %d %v, want 1", left, err)
	}

	status, raw = deleteWithKey(t, base+path, sessionKey)
	var second subjectErase
	_ = json.Unmarshal(raw, &second)
	if status != http.StatusOK || second.rows("account") != 0 || second.rows("identity_binding") != 0 || second.rows("refresh_token") != 0 {
		t.Errorf("repeat erase = %d %s, want 200 with nothing erased", status, raw)
	}
	status, _, raw = getWithKey(t, base+path, sessionKey)
	if status != http.StatusOK || !strings.Contains(string(raw), `"account":[]`) || !strings.Contains(string(raw), `"identities":[]`) {
		t.Errorf("export after erase = %d %s", status, raw)
	}

	if status, code, _ := getWithKey(t, base+"/internal/auth/subjects/not-a-uuid", sessionKey); status != http.StatusBadRequest || code != "validation_failed" {
		t.Errorf("a malformed id = %d %s", status, code)
	}
	if status, _, _ := getWithKey(t, h.public+path, sessionKey); status != http.StatusNotFound {
		t.Errorf("the route on the public listener = %d, want 404", status)
	}
}
