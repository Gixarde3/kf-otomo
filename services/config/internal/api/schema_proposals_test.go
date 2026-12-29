package api

import (
	"net/http"
	"strings"
	"testing"
)

const validSchemaPayload = `{"base_schema_version":3,"changes":[{"op":"set","path":["title"],"value":"Weapons"}],"message":"name it"}`

// TestCreateSchemaProposalValidation: a schema proposal is the PATCH body under kind
// "schema" with a namespace and no channel, refused on the PATCH's own rules before the
// store is reached.
func TestCreateSchemaProposalValidation(t *testing.T) {
	tests := []struct {
		name, body, wantIn string
	}{
		{"channel given", `{"kind":"schema","channel":"dev","namespace":"balance.weapons","payload":` + validSchemaPayload + `}`, "namespace, not a channel"},
		{"namespace missing", `{"kind":"schema","payload":` + validSchemaPayload + `}`, "namespace is required"},
		{"payload not an object", `{"kind":"schema","namespace":"balance.weapons","payload":[1]}`, "payload"},
		{"payload with unknown member", `{"kind":"schema","namespace":"balance.weapons","payload":{"base_schema_version":3,"changes":[{"op":"set","path":["a"],"value":1}],"x":1}}`, "payload"},
		{"base version missing", `{"kind":"schema","namespace":"balance.weapons","payload":{"changes":[{"op":"set","path":["a"],"value":1}]}}`, "base_schema_version is required"},
		{"base version zero", `{"kind":"schema","namespace":"balance.weapons","payload":{"base_schema_version":0,"changes":[{"op":"set","path":["a"],"value":1}]}}`, "at least 1"},
		{"a draft's base", `{"kind":"schema","namespace":"balance.weapons","payload":{"base_revision":3,"changes":[{"op":"set","path":["a"],"value":1}]}}`, "payload"},
		{"no changes", `{"kind":"schema","namespace":"balance.weapons","payload":{"base_schema_version":3,"changes":[]}}`, "changes must not be empty"},
		{"message too long", `{"kind":"schema","namespace":"balance.weapons","payload":{"base_schema_version":3,"changes":[{"op":"set","path":["a"],"value":1}],"message":"` + strings.Repeat("m", maxPublishMessage+1) + `"}}`, "message must be at most"},
		{"namespace on a release", `{"kind":"release","channel":"dev","namespace":"balance.weapons","payload":` + validPublishPayload + `}`, "only a schema proposal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := serveProposal(t, &Handlers{}, http.MethodPost, proposalsPath, proposalsPath, "", tt.body, "live_ops")
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
			}
			code, msg := errorEnvelope(t, w)
			if code != "validation_failed" {
				t.Errorf("code = %q, want validation_failed", code)
			}
			if !strings.Contains(msg, tt.wantIn) {
				t.Errorf("message %q does not contain %q", msg, tt.wantIn)
			}
		})
	}

	// A valid one gets past validation and reaches the missing store.
	body := `{"kind":"schema","namespace":"balance.weapons","payload":` + validSchemaPayload + `}`
	if w := serveProposal(t, &Handlers{}, http.MethodPost, proposalsPath, proposalsPath, "", body, "live_ops"); w.Code != http.StatusInternalServerError {
		t.Errorf("valid schema proposal = %d, want 500 from the missing store (%s)", w.Code, w.Body.String())
	}
}

// TestListProposalsKindFilter: kind is one of the four kinds; namespace is free text.
func TestListProposalsKindFilter(t *testing.T) {
	if w := serveProposal(t, &Handlers{}, http.MethodGet, proposalsPath, proposalsPath+"?kind=bogus", "", "", "viewer"); w.Code != http.StatusBadRequest {
		t.Errorf("?kind=bogus = %d, want 400", w.Code)
	}
	for _, q := range []string{"?kind=schema", "?kind=schema&namespace=balance.weapons", "?kind=release"} {
		if w := serveProposal(t, &Handlers{}, http.MethodGet, proposalsPath, proposalsPath+q, "", "", "viewer"); w.Code != http.StatusInternalServerError {
			t.Errorf("valid list %s without a store = %d, want 500", q, w.Code)
		}
	}
}

// TestSchemaGuardSeparatesAcceptedBreakage: a schema proposal shows the reviewer the
// breakage apart from the plain warnings.
func TestSchemaGuardSeparatesAcceptedBreakage(t *testing.T) {
	plain := schemaFinding{Source: "schema", Pointer: "/x-otomo-table", Message: "not reached"}
	broken := schemaFinding{Source: "draft", Pointer: "/rows/0/damage", Message: "must be integer"}
	g := &schemaGuard{warnings: []schemaFinding{plain, broken}, accepted: []schemaFinding{broken}}
	if got := g.plainWarnings(); len(got) != 1 || got[0] != plain {
		t.Errorf("plainWarnings = %v, want [%v]", got, plain)
	}
	if got := (&schemaGuard{}).plainWarnings(); len(got) != 0 {
		t.Errorf("plainWarnings of an empty guard = %v, want none", got)
	}
}
