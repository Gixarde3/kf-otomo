package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/store"
)

// The change-set endpoints' request rules, answered before the store is consulted. Every
// case here is a body a client can send and Config refuses, so this needs no Postgres;
// what the merge rule does with a valid body is asserted in the store's own tests.

func serveChangeSet(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	url := "/api/admin/config/namespaces/gameplay" + strings.TrimPrefix(path, "/api/admin/config/namespaces/{ns}")
	r := httptest.NewRequest(method, url, strings.NewReader(body))
	w := httptest.NewRecorder()
	(&Handlers{}).For(Route{Method: method, Path: path}).ServeHTTP(w, r)
	return w
}

// TestPatchDraftRejectsBadBodies covers §2.1's field rules for a draft save: the base
// revision is required and must be positive, at least one change must be sent, and a
// change the rule could not apply is a 400 rather than a half-applied save.
func TestPatchDraftRejectsBadBodies(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{
			name:       "missing base",
			body:       `{"changes":[{"op":"set","path":["a"],"value":1}]}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "validation_failed",
			wantField:  "base_revision",
		},
		{
			name:       "schema base on a draft save",
			body:       `{"base_schema_version":2,"changes":[{"op":"set","path":["a"],"value":1}]}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "validation_failed",
			wantField:  "base_revision",
		},
		{
			name:       "base is zero",
			body:       `{"base_revision":0,"changes":[{"op":"set","path":["a"],"value":1}]}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "validation_failed",
			wantField:  "base_revision",
		},
		{
			name:       "no changes",
			body:       `{"base_revision":4,"changes":[]}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "validation_failed",
			wantField:  "changes",
		},
		{
			name:       "unknown op",
			body:       `{"base_revision":4,"changes":[{"op":"replace","path":["a"],"value":1}]}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_body",
		},
		{
			name:       "add with was",
			body:       `{"base_revision":4,"changes":[{"op":"add","path":["a"],"was":null,"value":1}]}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_body",
		},
		{
			name:       "removing an array element",
			body:       `{"base_revision":4,"changes":[{"op":"remove","path":["a",0],"was":1}]}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_body",
		},
		{
			name:       "unknown member in a change",
			body:       `{"base_revision":4,"changes":[{"op":"set","path":["a"],"value":1,"from":2}]}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_body",
		},
		{
			name:       "unknown member in the set",
			body:       `{"base_revision":4,"changes":[{"op":"set","path":["a"],"value":1}],"extra":1}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_body",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := serveChangeSet(t, http.MethodPatch, draftsPath, tt.body)
			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tt.wantStatus, w.Body.String())
			}
			code, message := errorEnvelope(t, w)
			if code != tt.wantCode {
				t.Errorf("code = %q, want %q (%s)", code, tt.wantCode, w.Body.String())
			}
			if tt.wantField != "" && !strings.Contains(message, tt.wantField) {
				t.Errorf("message %q does not name %q", message, tt.wantField)
			}
		})
	}
}

// TestPatchSchemaRejectsBadBodies is the same set of rules for §2.6, where the base is a
// schema version: the draft spelling is refused rather than silently ignored.
func TestPatchSchemaRejectsBadBodies(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantField string
	}{
		{
			name:      "missing base",
			body:      `{"changes":[{"op":"set","path":["type"],"value":"object"}]}`,
			wantField: "base_schema_version",
		},
		{
			name:      "draft revision on a schema save",
			body:      `{"base_revision":3,"changes":[{"op":"set","path":["type"],"value":"object"}]}`,
			wantField: "base_schema_version",
		},
		{
			name:      "no changes",
			body:      `{"base_schema_version":2,"changes":[]}`,
			wantField: "changes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := serveChangeSet(t, http.MethodPatch, schemasPath, tt.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
			}
			code, message := errorEnvelope(t, w)
			if code != "validation_failed" {
				t.Errorf("code = %q, want validation_failed", code)
			}
			if !strings.Contains(message, tt.wantField) {
				t.Errorf("message %q does not name %q", message, tt.wantField)
			}
		})
	}
}

// TestPatchRoutesAreRegistered: a PATCH that reaches a handler at all proves the route
// table and the implemented map agree, which is the mistake this pair of maps invites.
func TestPatchRoutesAreRegistered(t *testing.T) {
	for _, route := range []struct {
		path string
		url  string
	}{
		{draftsPath, "/api/admin/config/namespaces/gameplay/draft"},
		{schemasPath, "/api/admin/config/namespaces/gameplay/schema"},
	} {
		r := httptest.NewRequest(http.MethodPatch, route.url, strings.NewReader(`{}`))
		w := httptest.NewRecorder()
		(&Handlers{}).For(Route{Method: http.MethodPatch, Path: route.path}).ServeHTTP(w, r)

		// A 501 is NotImplemented, which is what an unregistered pattern answers. An
		// empty body is a 400 from the handler, so any other status means it is wired.
		if w.Code == http.StatusNotImplemented {
			t.Errorf("PATCH %s is not implemented", route.path)
		}
	}
}

// TestChangeSetSaveResponseIsFlat: a PATCH 200 carries the draft's own fields beside
// `saves`, not nested under a wrapper — the client reads one object.
func TestChangeSetSaveResponseIsFlat(t *testing.T) {
	body := changeSetDraftResponse{
		draftResponse: draftResponse{
			Namespace:     "gameplay",
			Document:      json.RawMessage(`{"a":1}`),
			Revision:      4,
			UpdatedBy:     "usr_liveops",
			UpdatedByName: "Ben Okafor",
			UpdatedAt:     time.Unix(0, 0).UTC(),
		},
		Saves: []saveSummary{{
			Revision: 3,
			Actor:    "Ana Ruiz",
			At:       time.Unix(0, 0).UTC(),
		}},
	}

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"namespace", "document", "revision", "updated_by",
		"updated_by_name", "updated_at", "saves"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("response has no %q: %s", key, raw)
		}
	}
	if _, nested := decoded["draftResponse"]; nested {
		t.Errorf("response nested the draft under a wrapper: %s", raw)
	}
}

// TestConflictDetailsShape is §2.2's details object: the draft as it now stands, one
// entry per refused change with both values and who moved it, and the saves since the
// editor's base.
func TestConflictDetailsShape(t *testing.T) {
	draft := draftResponse{Namespace: "gameplay", Revision: 6, Document: json.RawMessage(`{}`)}
	details := conflictDetails{
		Draft: &draft,
		Conflicts: conflictEntries([]store.ConflictReport{{
			Conflict: store.Conflict{
				Index:      0,
				Op:         store.OpSet,
				Path:       []store.Segment{store.Key("abilities"), store.Pos(3), store.Key("value")},
				Was:        store.Some(0.5),
				Current:    store.Some(0.75),
				WholeArray: false,
				Reason:     "this element changed since this editor loaded it",
			},
			LastChangedBy: &store.SaveRef{Revision: 6, ActorName: "Ana Ruiz"},
		}}),
		Saves: saveSummaries([]store.SaveRef{{Revision: 5, ActorName: "Ben Okafor"}}),
	}

	raw, err := json.Marshal(details)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded struct {
		Draft struct {
			Revision int `json:"revision"`
		} `json:"draft"`
		Conflicts []struct {
			Change         int    `json:"change"`
			Path           []any  `json:"path"`
			Op             string `json:"op"`
			Was            any    `json:"was"`
			Current        any    `json:"current"`
			WasPresent     bool   `json:"was_present"`
			CurrentPresent bool   `json:"current_present"`
			Reason         string `json:"reason"`
			LastChangedBy  *struct {
				Revision int    `json:"revision"`
				Actor    string `json:"actor"`
			} `json:"last_changed_by"`
		} `json:"conflicts"`
		Saves []struct {
			Revision int    `json:"revision"`
			Actor    string `json:"actor"`
		} `json:"saves"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if decoded.Draft.Revision != 6 {
		t.Errorf("draft revision = %d, want 6", decoded.Draft.Revision)
	}
	if len(decoded.Conflicts) != 1 || len(decoded.Saves) != 1 {
		t.Fatalf("details = %s, want one conflict and one save", raw)
	}
	conflict := decoded.Conflicts[0]
	if conflict.Path[0] != "abilities" || conflict.Path[1] != float64(3) || conflict.Path[2] != "value" {
		t.Errorf("path = %v, want [abilities 3 value]", conflict.Path)
	}
	if !conflict.WasPresent || !conflict.CurrentPresent {
		t.Error("a conflict must say whether each side is present")
	}
	if conflict.LastChangedBy == nil || conflict.LastChangedBy.Actor != "Ana Ruiz" {
		t.Errorf("last_changed_by = %+v, want Ana Ruiz", conflict.LastChangedBy)
	}
}
