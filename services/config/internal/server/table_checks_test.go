package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/api"
	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// findingsOf reads details.errors (and details.warnings) from an error body, or warnings
// from a 200.
type findingsBody struct {
	Warnings []struct {
		Source  string `json:"source"`
		Pointer string `json:"pointer"`
		Message string `json:"message"`
	} `json:"warnings"`
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details struct {
			Errors []struct {
				Source    string `json:"source"`
				Namespace string `json:"namespace"`
				Pointer   string `json:"pointer"`
				Message   string `json:"message"`
			} `json:"errors"`
		} `json:"details"`
	} `json:"error"`
}

func findingsOf(t *testing.T, r response) findingsBody {
	t.Helper()
	var b findingsBody
	if err := json.Unmarshal([]byte(r.body), &b); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, r.body)
	}
	return b
}

func (b findingsBody) hasError(pointer, part string) bool {
	for _, e := range b.Error.Details.Errors {
		if e.Pointer == pointer && strings.Contains(e.Message, part) {
			return true
		}
	}
	return false
}

// TestTableKeysAndReferencesAreEnforced is design/17's CFG-F2 and CFG-F3 end to end, plus
// the schema save guard: a broken reference is refused when the schema is saved, a
// repeated key or dangling reference when a version is cut, a schema change that would
// strand another namespace's references or break existing data when it is saved, and a
// release whose references land outside it when it is published.
func TestTableKeysAndReferencesAreEnforced(t *testing.T) {
	db := openTestDB(t)
	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	h := newHarness(t, nil, &api.Handlers{
		Store:   db,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Schemas: &schema.Cache{},
		Blobs:   blobs,
	})
	admin := h.token(t, []string{"admin"}, nil)
	liveOps := h.token(t, []string{"live_ops"}, nil)
	actor := store.Entry{ActorID: "staff-1", ActorName: "Table Operator"}
	ctx := t.Context()

	stamp := time.Now().UnixNano()
	abilities := fmt.Sprintf("tbl.abilities_%d", stamp)
	units := fmt.Sprintf("tbl.units_%d", stamp)
	for _, ns := range []string{abilities, units} {
		if _, err := db.CreateNamespace(ctx, ns, "client", "", actor); err != nil {
			t.Fatalf("CreateNamespace(%s): %v", ns, err)
		}
	}

	schemaVersions := map[string]int{abilities: 1, units: 1}
	putSchema := func(ns, body, query string) response {
		t.Helper()
		path := "/api/admin/config/namespaces/" + ns + "/schema" + query
		resp := h.doJSONHeaders(t, http.MethodPut, path, admin, body,
			map[string]string{"If-Match": fmt.Sprintf(`"%d"`, schemaVersions[ns])})
		if resp.status == http.StatusOK {
			schemaVersions[ns]++
		}
		return resp
	}
	revisions := map[string]int{abilities: 1, units: 1}
	saveDraft := func(ns, body string) {
		t.Helper()
		if _, err := db.SaveDraft(ctx, ns, []byte(body), revisions[ns], actor); err != nil {
			t.Fatalf("SaveDraft(%s): %v", ns, err)
		}
		revisions[ns]++
	}
	cutVersion := func(ns string) response {
		t.Helper()
		return h.doJSON(t, http.MethodPost, "/api/admin/config/namespaces/"+ns+"/versions", liveOps,
			fmt.Sprintf(`{"message":"cut","revision":%d}`, revisions[ns]))
	}

	abilitiesSchema := `{"type":"object","properties":{"rows":{"type":"array","x-otomo-key":"id",
	  "items":{"type":"object","required":["id"],"properties":{"id":{"type":"integer"},"name":{"type":"string"}}}}}}`
	unitsSchema := `{"type":"object","properties":{"rows":{"type":"array","x-otomo-key":"id",
	  "items":{"type":"object","required":["id"],"properties":{"id":{"type":"integer"},
	  "abilityId":{"type":"integer","x-otomo-ref":{"namespace":"` + abilities + `","table":"/rows"}}}}}}}`

	// A key that names no column is refused with its location.
	resp := putSchema(abilities, strings.Replace(abilitiesSchema, `"x-otomo-key":"id"`, `"x-otomo-key":"nope"`, 1), "")
	if resp.status != http.StatusBadRequest || !findingsOf(t, resp).hasError("/properties/rows/x-otomo-key", `"nope"`) {
		t.Fatalf("broken key = %d %s, want 400 at /properties/rows/x-otomo-key", resp.status, resp.body)
	}
	if resp := putSchema(abilities, abilitiesSchema, ""); resp.status != http.StatusOK {
		t.Fatalf("abilities schema = %d %s", resp.status, resp.body)
	}
	saveDraft(abilities, `{"rows":[{"id":10,"name":"Burn"},{"id":11,"name":"Freeze"}]}`)
	if resp := cutVersion(abilities); resp.status != http.StatusCreated {
		t.Fatalf("abilities v1 = %d %s", resp.status, resp.body)
	}

	// A reference into a namespace that does not exist is refused.
	resp = putSchema(units, strings.Replace(unitsSchema, abilities, "tbl.nowhere", 1), "")
	if resp.status != http.StatusBadRequest ||
		!findingsOf(t, resp).hasError("/properties/rows/items/properties/abilityId/x-otomo-ref", "does not exist") {
		t.Fatalf("ref to nowhere = %d %s, want 400", resp.status, resp.body)
	}
	// A reference whose type cannot match the target's key is refused.
	resp = putSchema(units, strings.Replace(unitsSchema, `"abilityId":{"type":"integer"`, `"abilityId":{"type":"string"`, 1), "")
	if resp.status != http.StatusBadRequest || !strings.Contains(resp.body, "could never match") {
		t.Fatalf("ref of the wrong type = %d %s, want 400", resp.status, resp.body)
	}
	if resp := putSchema(units, unitsSchema, ""); resp.status != http.StatusOK {
		t.Fatalf("units schema = %d %s", resp.status, resp.body)
	}

	// A repeated key and a dangling reference: draft validation reports both, and a
	// version cut refuses with 422 and both pointers.
	bad := `{"rows":[{"id":1,"abilityId":10},{"id":1,"abilityId":99}]}`
	resp = h.doJSON(t, http.MethodPost, "/api/admin/config/namespaces/"+units+"/draft/validate", liveOps,
		`{"document":`+bad+`}`)
	var verdict struct {
		Valid    bool `json:"valid"`
		Warnings []struct {
			Pointer string `json:"pointer"`
		} `json:"warnings"`
	}
	if resp.status != http.StatusOK || json.Unmarshal([]byte(resp.body), &verdict) != nil {
		t.Fatalf("validate = %d %s", resp.status, resp.body)
	}
	// Valid: a draft may disagree with other tables (D3), and the editor saves only
	// what is valid. Both problems come back as warnings, which a version cut refuses.
	warned := map[string]bool{}
	for _, w := range verdict.Warnings {
		warned[w.Pointer] = true
	}
	if !verdict.Valid || !warned["/rows/1/id"] || !warned["/rows/1/abilityId"] {
		t.Fatalf("validate = %s, want valid with both problems as warnings", resp.body)
	}
	saveDraft(units, bad)
	resp = cutVersion(units)
	if resp.status != http.StatusUnprocessableEntity {
		t.Fatalf("bad units version = %d %s, want 422", resp.status, resp.body)
	}
	if f := findingsOf(t, resp); !f.hasError("/rows/1/id", "already used") || !f.hasError("/rows/1/abilityId", "has the key 99") {
		t.Errorf("422 does not locate both problems: %s", resp.body)
	}
	saveDraft(units, `{"rows":[{"id":1,"abilityId":10},{"id":2,"abilityId":11}]}`)
	resp = cutVersion(units)
	if resp.status != http.StatusCreated {
		t.Fatalf("units v1 = %d %s", resp.status, resp.body)
	}
	var unitsV1 struct {
		Version int `json:"version"`
	}
	_ = json.Unmarshal([]byte(resp.body), &unitsV1)

	// Removing the key units references is refused while units references it.
	resp = putSchema(abilities, strings.Replace(abilitiesSchema, `"x-otomo-key":"id",`, ``, 1), "")
	if resp.status != http.StatusBadRequest || !strings.Contains(resp.body, units) {
		t.Fatalf("dropping a referenced key = %d %s, want 400 naming %s", resp.status, resp.body, units)
	}

	// Making name required breaks nothing while every row has one...
	required := strings.Replace(abilitiesSchema, `"required":["id"]`, `"required":["id","name"]`, 1)
	// ...but a draft row without one makes it a breaking change: 409 with the row, and
	// accept_breaking saves it with the same list as warnings.
	saveDraft(abilities, `{"rows":[{"id":10,"name":"Burn"},{"id":11,"name":"Freeze"},{"id":12}]}`)
	resp = putSchema(abilities, required, "")
	if resp.status != http.StatusConflict {
		t.Fatalf("breaking schema = %d %s, want 409", resp.status, resp.body)
	}
	if f := findingsOf(t, resp); f.Error.Code != "breaking_change" || !f.hasError("/rows/2", "name") {
		t.Fatalf("409 = %s, want breaking_change at /rows/2", resp.body)
	}
	resp = putSchema(abilities, required, "?accept_breaking=true")
	if resp.status != http.StatusOK {
		t.Fatalf("accepted breaking schema = %d %s, want 200", resp.status, resp.body)
	}
	if f := findingsOf(t, resp); len(f.Warnings) == 0 || f.Warnings[0].Source != "draft" {
		t.Errorf("accepted save warnings = %s, want the draft's row", resp.body)
	}

	// A release must carry what its references point at.
	head, err := db.HeadRelease(ctx, "dev")
	if err != nil {
		t.Fatalf("HeadRelease: %v", err)
	}
	publish := func(versions string) response {
		t.Helper()
		return h.doJSON(t, http.MethodPost, "/api/admin/config/channels/dev/releases", liveOps, fmt.Sprintf(
			`{"base_release_id":%d,"versions":[%s],"packs":[],"min_client_version":"1.0.0","message":"tables"}`,
			head, versions))
	}
	resp = publish(fmt.Sprintf(`{"namespace":%q,"version":%d}`, units, unitsV1.Version))
	if resp.status != http.StatusUnprocessableEntity || !strings.Contains(resp.body, "not in this release") {
		t.Fatalf("release without abilities = %d %s, want 422", resp.status, resp.body)
	}

	// Abilities v2 drops row 11, which units v1 references.
	saveDraft(abilities, `{"rows":[{"id":10,"name":"Burn"},{"id":12,"name":"Shock"}]}`)
	resp = cutVersion(abilities)
	if resp.status != http.StatusCreated {
		t.Fatalf("abilities v2 = %d %s", resp.status, resp.body)
	}
	resp = publish(fmt.Sprintf(`{"namespace":%q,"version":%d},{"namespace":%q,"version":2}`, units, unitsV1.Version, abilities))
	if resp.status != http.StatusUnprocessableEntity || !findingsOf(t, resp).hasError("/rows/1/abilityId", "11") {
		t.Fatalf("release with a dangling ref = %d %s, want 422 at /rows/1/abilityId", resp.status, resp.body)
	}
	resp = publish(fmt.Sprintf(`{"namespace":%q,"version":%d},{"namespace":%q,"version":1}`, units, unitsV1.Version, abilities))
	if resp.status != http.StatusCreated {
		t.Fatalf("consistent release = %d %s, want 201", resp.status, resp.body)
	}
}
