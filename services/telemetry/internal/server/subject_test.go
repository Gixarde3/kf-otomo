package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/api"
	"github.com/otomo-live/otomo/services/telemetry/internal/config"
	"github.com/otomo-live/otomo/services/telemetry/internal/servicekey"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
)

// privacyKey is 32 random bytes, base64url: what generate-secrets.sh writes.
const privacyKey = "c2Vzc2lvbi1wcml2YWN5LWtleS10aGF0LWlzLWxvbmctZW5vdWdoLTMy"

// subjects is the subject store in memory, keyed by the HMAC it is asked for.
type subjects struct {
	sessions map[string]int64
	asked    []string
}

func (s *subjects) ExportSubject(_ context.Context, h string) (store.Subject, error) {
	s.asked = append(s.asked, h)
	out := store.Subject{Sessions: []store.SubjectSession{}, Truncated: map[string]bool{}}
	for i := int64(0); i < s.sessions[h]; i++ {
		out.Sessions = append(out.Sessions, store.SubjectSession{SessionID: "s"})
	}
	return out, nil
}

func (s *subjects) EraseSubject(_ context.Context, h string) (store.Erased, error) {
	s.asked = append(s.asked, h)
	n := s.sessions[h]
	delete(s.sessions, h)
	return store.Erased{Sessions: n}, nil
}

func internalHandler(t *testing.T, sub *subjects, hmacKey []byte) http.Handler {
	t.Helper()
	path := filepath.Join(t.TempDir(), "telemetry_session.key")
	if err := os.WriteFile(path, []byte(privacyKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := servicekey.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := New(config.Config{InternalAddr: ":0"}, Deps{
		InternalHandlers: api.SubjectHandlers(api.SubjectDeps{Store: sub, HMACKey: hmacKey}),
		InternalKey:      key,
	})
	h, err := srv.InternalHandler()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func call(h http.Handler, method, path, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestSubjectRoutesOnTheInternalListener: the key is required, the player id is filed under the
// service's HMAC (never asked for as itself), export and erase answer the contract, and erase is
// idempotent.
func TestSubjectRoutesOnTheInternalListener(t *testing.T) {
	hmacKey := []byte("an-hmac-key-of-at-least-thirty-two-bytes")
	player := uuid.New()
	h := api.PlayerHMAC(hmacKey, player)
	sub := &subjects{sessions: map[string]int64{h: 2}}
	srv := internalHandler(t, sub, hmacKey)
	path := "/internal/telemetry/subjects/" + player.String()

	if rec := call(srv, http.MethodGet, path, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", rec.Code)
	}
	if rec := call(srv, http.MethodGet, path, "d3Jvbmcta2V5LXRoYXQtaXMtbG9uZy1lbm91Z2gtZm9yLTMyLWJ5dGVz"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d", rec.Code)
	}
	if rec := call(srv, http.MethodGet, "/internal/telemetry/subjects/nope", privacyKey); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed id: %d", rec.Code)
	}

	rec := call(srv, http.MethodGet, path, privacyKey)
	var export struct {
		Service  string `json:"service"`
		PlayerID string `json:"player_id"`
		Data     struct {
			Sessions []json.RawMessage `json:"client_sessions"`
		} `json:"data"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &export) != nil ||
		export.Service != "telemetry" || export.PlayerID != player.String() || len(export.Data.Sessions) != 2 {
		t.Fatalf("export: %d %s", rec.Code, rec.Body)
	}

	for i, want := range []int64{2, 0} {
		rec := call(srv, http.MethodDelete, path, privacyKey)
		var erase struct {
			Actions []struct {
				Table string `json:"table"`
				Rule  string `json:"rule"`
				Rows  int64  `json:"rows"`
			} `json:"actions"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &erase) != nil {
			t.Fatalf("erase %d: %d %s", i, rec.Code, rec.Body)
		}
		if erase.Actions[0].Table != "client_session" || erase.Actions[0].Rows != want {
			t.Fatalf("erase %d = %+v", i, erase.Actions)
		}
	}
	for _, asked := range sub.asked {
		if asked != h {
			t.Fatalf("the store was asked for %q, not the player's HMAC", asked)
		}
	}
}
