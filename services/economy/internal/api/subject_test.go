package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/store"
)

type fakeSubjects struct {
	gotExport, gotErase uuid.UUID
}

func (f *fakeSubjects) ExportSubject(_ context.Context, id uuid.UUID) (store.SubjectExport, error) {
	f.gotExport = id
	return store.SubjectExport{Data: map[string][]json.RawMessage{"ledger_accounts": {json.RawMessage(`{"currency":"coin"}`)}},
		Truncated: map[string]bool{"ledger_entries": true}}, nil
}

func (f *fakeSubjects) EraseSubject(_ context.Context, id uuid.UUID) ([]store.SubjectAction, error) {
	f.gotErase = id
	return []store.SubjectAction{{Table: "ledger_account", Rule: "anonymised", Rows: 2}}, nil
}

func serveSubject(t *testing.T, h http.Handler, method, id string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(method+" "+InternalPrefix+"/subjects/{player_id}", h)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, InternalPrefix+"/subjects/"+id, nil))
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

func TestSubjectExportAndEraseBodies(t *testing.T) {
	f := &fakeSubjects{}
	d := Deps{Subjects: f}

	status, body := serveSubject(t, ExportSubject(d), http.MethodGet, playerID.String())
	if status != http.StatusOK || body["service"] != "economy" || body["player_id"] != playerID.String() || body["schema_version"] != float64(1) {
		t.Fatalf("export = %d %v", status, body)
	}
	if data, _ := body["data"].(map[string]any); data["ledger_accounts"] == nil {
		t.Fatalf("export data = %v", body["data"])
	}
	if tr, _ := body["truncated"].(map[string]any); tr["ledger_entries"] != true {
		t.Fatalf("export truncated = %v", body["truncated"])
	}
	if f.gotExport != playerID {
		t.Fatalf("exported %s, want %s", f.gotExport, playerID)
	}

	status, body = serveSubject(t, EraseSubject(d), http.MethodDelete, playerID.String())
	actions, _ := body["actions"].([]any)
	if status != http.StatusOK || len(actions) != 1 || f.gotErase != playerID {
		t.Fatalf("erase = %d %v", status, body)
	}

	for _, h := range []http.Handler{ExportSubject(d), EraseSubject(d)} {
		status, body := serveSubject(t, h, http.MethodGet, "not-a-uuid")
		if status == http.StatusOK {
			status, body = serveSubject(t, h, http.MethodDelete, "not-a-uuid")
		}
		if status != http.StatusBadRequest || body["error"].(map[string]any)["code"] != "validation_failed" {
			t.Fatalf("malformed id = %d %v", status, body)
		}
	}
}
