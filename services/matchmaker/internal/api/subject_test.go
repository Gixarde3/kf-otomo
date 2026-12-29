package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

type fakeSubjects struct {
	exported, erased string
	fail             bool
}

func (f *fakeSubjects) ExportSubject(_ context.Context, id string) (store.SubjectExport, error) {
	f.exported = id
	if f.fail {
		return store.SubjectExport{}, errors.New("down")
	}
	return store.SubjectExport{FormedMatches: []store.FormedMatchRow{{MatchID: "m"}}, RegisteredMatches: []store.RegisteredMatchRow{}}, nil
}

func (f *fakeSubjects) EraseSubject(_ context.Context, id string) ([]store.SubjectAction, error) {
	f.erased = id
	return []store.SubjectAction{{Table: "match_player", Rule: "deleted", Rows: 2}}, nil
}

func subjectCall(t *testing.T, d Deps, method, id string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	for pattern, h := range Handlers(d) {
		mux.Handle(pattern, h)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, InternalPrefix+"/subjects/"+id, nil))
	return rec
}

func TestSubjectRoutesAnswerTheContract(t *testing.T) {
	const id = "018F4A3E-1C2D-7ABC-8DEF-00000000F0A1"
	f := &fakeSubjects{}
	rec := subjectCall(t, Deps{Subjects: f}, http.MethodGet, id)
	var exp struct {
		SchemaVersion int    `json:"schema_version"`
		Service       string `json:"service"`
		PlayerID      string `json:"player_id"`
		Data          struct {
			FormedMatches []map[string]any `json:"formed_matches"`
		} `json:"data"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &exp) != nil || exp.SchemaVersion != 1 ||
		exp.Service != "matchmaker" || len(exp.Data.FormedMatches) != 1 {
		t.Fatalf("export = %d %s", rec.Code, rec.Body)
	}
	// The id reaches the store in its canonical form, so it matches the stored uuid text.
	if f.exported != "018f4a3e-1c2d-7abc-8def-00000000f0a1" {
		t.Fatalf("store saw %q", f.exported)
	}

	rec = subjectCall(t, Deps{Subjects: f}, http.MethodDelete, id)
	var er struct {
		Actions []store.SubjectAction `json:"actions"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &er) != nil || len(er.Actions) != 1 || er.Actions[0].Rule != "deleted" {
		t.Fatalf("erase = %d %s", rec.Code, rec.Body)
	}

	if rec := subjectCall(t, Deps{Subjects: f}, http.MethodGet, "not-a-uuid"); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed id = %d", rec.Code)
	}
	if rec := subjectCall(t, Deps{Subjects: &fakeSubjects{fail: true}}, http.MethodGet, id); rec.Code != http.StatusInternalServerError {
		t.Fatalf("store failure = %d", rec.Code)
	}
	if rec := subjectCall(t, Deps{}, http.MethodDelete, id); rec.Code != http.StatusInternalServerError {
		t.Fatalf("no store = %d", rec.Code)
	}
}
