package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/config"
	"github.com/otomo-live/otomo/services/chat/internal/servicekey"
	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// sessionKey is a second 32-byte key, the one Session's privacy orchestrator presents.
const sessionKey = "c2Vzc2lvbi1wcml2YWN5LWtleS10aGF0LWlzLWxvbmctZW5vdWdoLTMy"

// fakeSubjects is the subject store in memory: one player's messages until erased.
type fakeSubjects struct {
	held map[string][]store.SubjectMessage
}

func (f *fakeSubjects) ExportSubject(_ context.Context, id string) ([]store.SubjectMessage, bool, error) {
	return append([]store.SubjectMessage{}, f.held[id]...), false, nil
}

func (f *fakeSubjects) EraseSubject(_ context.Context, id string) (int64, error) {
	n := int64(len(f.held[id]))
	delete(f.held, id)
	return n, nil
}

func subjectHandler(t *testing.T, withSessionKey bool) (http.Handler, *fakeSubjects) {
	t.Helper()
	dir := t.TempDir()
	paths := map[servicekey.Role]string{servicekey.RoleAdapter: dir + "/chat_adapter.key"}
	if err := writeFile(paths[servicekey.RoleAdapter], adapterKey); err != nil {
		t.Fatal(err)
	}
	if withSessionKey {
		paths[servicekey.RoleSession] = dir + "/chat_session.key"
		if err := writeFile(paths[servicekey.RoleSession], sessionKey); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	subjects := &fakeSubjects{held: map[string][]store.SubjectMessage{
		playerID: {{ChannelID: "party:" + partyID, Seq: 1, SentAt: time.Unix(0, 0).UTC(), Body: "hello"}},
	}}
	srv := New(config.Config{ReadTimeout: time.Second, WriteTimeout: time.Second}, Deps{Keys: keys, Subjects: subjects})
	return srv.apiHandler(), subjects
}

func subjectCall(h http.Handler, method, id, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/internal/chat/subjects/"+id, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestSubjectRoutes: export then erase with Session's key, idempotent; the adapter key is not
// admitted, a malformed id is a 400.
func TestSubjectRoutes(t *testing.T) {
	h, _ := subjectHandler(t, true)

	if rec := subjectCall(h, http.MethodGet, playerID, adapterKey); rec.Code != http.StatusForbidden {
		t.Fatalf("adapter key: status %d, want 403", rec.Code)
	}
	if rec := subjectCall(h, http.MethodGet, "nope", sessionKey); rec.Code != http.StatusBadRequest || code(t, rec) != "validation_failed" {
		t.Fatalf("malformed id: status %d", rec.Code)
	}

	rec := subjectCall(h, http.MethodGet, playerID, sessionKey)
	var export struct {
		SchemaVersion int    `json:"schema_version"`
		Service       string `json:"service"`
		PlayerID      string `json:"player_id"`
		Data          struct {
			Messages []store.SubjectMessage `json:"messages"`
		} `json:"data"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &export) != nil {
		t.Fatalf("export: %d %s", rec.Code, rec.Body)
	}
	if export.SchemaVersion != 1 || export.Service != "chat" || export.PlayerID != playerID || len(export.Data.Messages) != 1 {
		t.Fatalf("export = %+v", export)
	}

	for i, want := range []int64{1, 0} {
		rec := subjectCall(h, http.MethodDelete, playerID, sessionKey)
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
		if erase.Actions[0].Table != "chat_message" || erase.Actions[0].Rule != "deleted" || erase.Actions[0].Rows != want {
			t.Fatalf("erase %d = %+v", i, erase.Actions)
		}
	}
}

// TestSubjectRoutesWithoutTheKey: a deployment without CHAT_PRIVACY_KEY_PATH starts, and the
// subject routes refuse every caller.
func TestSubjectRoutesWithoutTheKey(t *testing.T) {
	h, subjects := subjectHandler(t, false)
	if rec := subjectCall(h, http.MethodDelete, playerID, sessionKey); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
	if len(subjects.held) != 1 {
		t.Fatal("an unkeyed caller erased something")
	}
}
