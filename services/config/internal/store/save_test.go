package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/store"
)

// Change-based saves against a real Postgres: design/18-concurrent-editing.md §2.2 through
// §2.4. The merge rule itself is tested without a database in changes_test.go; what is
// left here is the part that needs one — the lock, the revision check, the name column, and
// the audit entry that doubles as the change log.

// seedDraft replaces a namespace's draft body through the whole-document PUT and returns
// the revision that write produced.
func seedDraft(t *testing.T, db *store.DB, name string, body string, actor store.Entry) int {
	t.Helper()
	ctx := context.Background()

	current, err := db.Draft(ctx, name)
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	saved, err := db.SaveDraft(ctx, name, []byte(body), current.Revision, actor)
	if err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	return saved.Revision
}

// draftDocument reads the draft body back as a decoded value.
func draftDocument(t *testing.T, db *store.DB, name string) any {
	t.Helper()

	draft, err := db.Draft(context.Background(), name)
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	var value any
	if err := json.Unmarshal(draft.Body, &value); err != nil {
		t.Fatalf("decode draft body: %v", err)
	}
	return value
}

// TestApplyDraftChangesMergesDisjointEdits is CFG-G2's headline criterion: two editors on
// one namespace, editing different elements, both save with no dialog, and each sees the
// other's change afterwards.
func TestApplyDraftChangesMergesDisjointEdits(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.patch_draft")

	base := seedDraft(t, db, name, `{"level":3,"title":"start"}`, actor)

	// Editor one renames the title.
	first, err := db.ApplyDraftChanges(ctx, name, changeSet(t, base,
		`{"op":"set","path":["title"],"was":"start","value":"start here"}`), actor)
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	if first.Draft.Revision != base+1 {
		t.Errorf("revision = %d, want %d", first.Draft.Revision, base+1)
	}

	// Editor two, still on the original revision, changes the level.
	ana := store.Entry{ActorID: "ana-id", ActorName: "Ana Ruiz"}
	second, err := db.ApplyDraftChanges(ctx, name, changeSet(t, base,
		`{"op":"set","path":["level"],"was":3,"value":4}`), ana)
	if err != nil {
		t.Fatalf("second save (base %d, live %d): %v", base, first.Draft.Revision, err)
	}

	if len(second.Saves) != 1 {
		t.Fatalf("saves merged in = %+v, want the first editor's save", second.Saves)
	}
	if second.Saves[0].Revision != base+1 || second.Saves[0].ActorName != actor.ActorName {
		t.Errorf("merged save = %+v, want revision %d by %q", second.Saves[0], base+1, actor.ActorName)
	}
	if second.Draft.UpdatedByName != ana.ActorName {
		t.Errorf("updated_by_name = %q, want %q", second.Draft.UpdatedByName, ana.ActorName)
	}

	merged := draftDocument(t, db, name)
	if !reflectJSONEqual(merged, `{"level":4,"title":"start here"}`) {
		t.Errorf("draft = %v, want both edits", merged)
	}
}

// TestApplyDraftChangesConflictNamesTheSave is CFG-G3: a conflict names the save that last
// changed its path, and the refused set writes nothing.
func TestApplyDraftChangesConflictNamesTheSave(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.patch_conflict")

	base := seedDraft(t, db, name, `{"damage":0.5}`, actor)

	ben := store.Entry{ActorID: "ben-id", ActorName: "Ben Okafor"}
	if _, err := db.ApplyDraftChanges(ctx, name, changeSet(t, base,
		`{"op":"set","path":["damage"],"was":0.5,"value":0.75}`), ben); err != nil {
		t.Fatalf("Ben's save: %v", err)
	}
	auditBefore := countDraftAudit(t, db, ctx, name)

	result, err := db.ApplyDraftChanges(ctx, name, changeSet(t, base,
		`{"op":"set","path":["damage"],"was":0.5,"value":0.6}`), actor)
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if result.Draft.Revision != base+1 {
		t.Errorf("refused result revision = %d, want the live %d", result.Draft.Revision, base+1)
	}
	if len(result.Conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want 1", result.Conflicts)
	}
	conflict := result.Conflicts[0]
	if conflict.LastChangedBy == nil {
		t.Fatal("conflict names no save")
	}
	if conflict.LastChangedBy.ActorName != ben.ActorName || conflict.LastChangedBy.Revision != base+1 {
		t.Errorf("last_changed_by = %+v, want %q at revision %d", conflict.LastChangedBy, ben.ActorName, base+1)
	}
	if len(result.Saves) != 1 || result.Saves[0].ActorName != ben.ActorName {
		t.Errorf("saves = %+v, want Ben's save", result.Saves)
	}

	// All or nothing (E4): the draft and the log are untouched.
	if auditAfter := countDraftAudit(t, db, ctx, name); auditAfter != auditBefore {
		t.Errorf("audit rows = %d, want %d: a refused set wrote something", auditAfter, auditBefore)
	}
	if got := draftDocument(t, db, name); !reflectJSONEqual(got, `{"damage":0.75}`) {
		t.Errorf("draft = %v, want Ben's value only", got)
	}
}

// TestApplyDraftChangesRowDeletedThenEditedConflicts is the case rule 2 exists for: the
// deleted row's position now holds an equal value, and the edit still must not land.
func TestApplyDraftChangesRowDeletedThenEditedConflicts(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.patch_rows")

	base := seedDraft(t, db, name,
		`{"conditions":[{"name":"Bleed"},{"name":"Burn"}]}`, actor)

	// A colleague deletes the second row: the array as a whole changed.
	if _, err := db.ApplyDraftChanges(ctx, name, changeSet(t, base,
		`{"op":"set","path":["conditions"],"was":[{"name":"Bleed"},{"name":"Burn"}],"value":[{"name":"Bleed"}]}`),
		actor); err != nil {
		t.Fatalf("delete row: %v", err)
	}

	// Our edit addresses position 0, which still holds "Bleed" — an equal value.
	result, err := db.ApplyDraftChanges(ctx, name, changeSet(t, base,
		`{"op":"set","path":["conditions",0,"name"],"was":"Bleed","value":"Bleeding"}`), actor)
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict despite the equal value", err)
	}
	// The conflict names the array that moved, and it carries the value that is really
	// there, so the editor can show a person what they are choosing between.
	if len(result.Conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want 1", result.Conflicts)
	}
	if reason := result.Conflicts[0].Reason; !strings.Contains(reason, "/conditions") {
		t.Errorf("reason = %q, want a sentence naming /conditions", reason)
	}
	if got := result.Conflicts[0].Current.JSON; got != "Bleed" {
		t.Errorf("conflict current = %#v, want the value at the position", got)
	}
}

// TestApplyDraftChangesStoresTheSaverName is CFG-G1: the name comes from the token and is
// returned, so a conflict never has to print a UUID.
func TestApplyDraftChangesStoresTheSaverName(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.patch_names")
	base := seedDraft(t, db, name, `{}`, actor)

	named := store.Entry{ActorID: "3f9c2a1e-uuid", ActorName: "Ana Ruiz"}
	result, err := db.ApplyDraftChanges(ctx, name, changeSet(t, base,
		`{"op":"add","path":["title"],"value":"start"}`), named)
	if err != nil {
		t.Fatalf("ApplyDraftChanges: %v", err)
	}
	if result.Draft.UpdatedByName != named.ActorName {
		t.Errorf("returned name = %q, want %q", result.Draft.UpdatedByName, named.ActorName)
	}

	read, err := db.Draft(ctx, name)
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	if read.UpdatedByName != named.ActorName || read.UpdatedBy != named.ActorID {
		t.Errorf("stored id/name = %q/%q, want %q/%q",
			read.UpdatedBy, read.UpdatedByName, named.ActorID, named.ActorName)
	}
}

// TestApplyDraftChangesBaseAheadIsStale: a client that claims a revision the server has not
// reached is malformed, not concurrent, and is refused without writing.
func TestApplyDraftChangesBaseAheadIsStale(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.patch_ahead")

	if _, err := db.ApplyDraftChanges(ctx, name, changeSet(t, 99,
		`{"op":"add","path":["x"],"value":1}`), actor); !errors.Is(err, store.ErrStaleRevision) {
		t.Fatalf("err = %v, want ErrStaleRevision", err)
	}
}

// TestSaveDraftPUTLogsAChangeLog is E5: a whole-document PUT is diffed and logged like a
// PATCH, so a later change set merges against it instead of conflicting on everything.
func TestSaveDraftPUTLogsAChangeLog(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.put_log")

	base := seedDraft(t, db, name, `{"level":3,"conditions":[{"name":"Bleed"}]}`, actor)
	if _, err := db.SaveDraft(ctx, name, []byte(`{"level":4,"conditions":[{"name":"Bleed"},{"name":"Burn"}]}`),
		base, actor); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}

	var details []byte
	if err := db.Pool.QueryRow(ctx,
		`SELECT details FROM audit_log
		  WHERE action = 'draft.save' AND target = $1
		  ORDER BY at DESC, id DESC LIMIT 1`, name).Scan(&details); err != nil {
		t.Fatalf("read save detail: %v", err)
	}
	var logged struct {
		Revision int      `json:"revision"`
		Paths    []string `json:"paths"`
		Whole    []string `json:"whole"`
	}
	if err := json.Unmarshal(details, &logged); err != nil {
		t.Fatalf("decode save detail: %v", err)
	}
	if logged.Revision != base+1 {
		t.Errorf("logged revision = %d, want %d", logged.Revision, base+1)
	}
	if !containsString(logged.Paths, "/level") {
		t.Errorf("paths = %v, want /level", logged.Paths)
	}
	if !containsString(logged.Whole, "/conditions") {
		t.Errorf("whole = %v, want /conditions: a row was added", logged.Whole)
	}

	// And the log is load-bearing: an element edit under that array now conflicts even
	// though the position itself is unchanged.
	if _, err := db.ApplyDraftChanges(ctx, name, changeSet(t, base,
		`{"op":"set","path":["conditions",0,"name"],"was":"Bleed","value":"Bleeding"}`), actor); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want a conflict after the PUT moved /conditions", err)
	}
}

// TestApplySchemaChangesAppendsVersions is CFG-G4: two admins editing different keywords
// both land, as consecutive schema versions.
func TestApplySchemaChangesAppendsVersions(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.patch_schema")

	// A namespace starts at schema v1 {}. Give it a shape worth editing.
	schema := `{"type":"object","properties":{"level":{"type":"integer"}},"required":["level"]}`
	expected := 1
	if _, err := db.ReplaceSchema(ctx, name, []byte(schema), &expected, actor); err != nil {
		t.Fatalf("ReplaceSchema: %v", err)
	}
	base := 2

	// Admin one adds a property.
	first, err := db.ApplySchemaChanges(ctx, name, schemaChangeSet(t, base,
		`{"op":"add","path":["properties","title"],"value":{"type":"string"}}`), nil, actor)
	if err != nil {
		t.Fatalf("first schema save: %v", err)
	}
	if first.Schema.SchemaVersion != base+1 {
		t.Errorf("schema version = %d, want %d", first.Schema.SchemaVersion, base+1)
	}

	// Admin two, still on v2, adds a required entry. `required` is an array, so this is
	// a whole-array change; nothing else moved in it, so it holds.
	ana := store.Entry{ActorID: "ana-id", ActorName: "Ana Ruiz"}
	second, err := db.ApplySchemaChanges(ctx, name, schemaChangeSet(t, base,
		`{"op":"set","path":["required"],"was":["level"],"value":["level","title"]}`), nil, ana)
	if err != nil {
		t.Fatalf("second schema save (base v%d, live v%d): %v", base, first.Schema.SchemaVersion, err)
	}
	if second.Schema.SchemaVersion != base+2 {
		t.Errorf("schema version = %d, want %d", second.Schema.SchemaVersion, base+2)
	}
	if second.Schema.CreatedByName != ana.ActorName {
		t.Errorf("created_by_name = %q, want %q", second.Schema.CreatedByName, ana.ActorName)
	}
	if len(second.Saves) != 1 || second.Saves[0].ActorName != actor.ActorName {
		t.Errorf("saves = %+v, want the first admin's save", second.Saves)
	}

	read, err := db.LatestSchema(ctx, name)
	if err != nil {
		t.Fatalf("LatestSchema: %v", err)
	}
	var body any
	if err := json.Unmarshal(read.Body, &body); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	if !reflectJSONEqual(body, `{"type":"object","properties":{"level":{"type":"integer"},"title":{"type":"string"}},"required":["level","title"]}`) {
		t.Errorf("schema = %s, want both edits", read.Body)
	}
}

// TestApplySchemaChangesRunsTheCompileCheck: a merged schema that is not valid JSON Schema
// must not become a version.
func TestApplySchemaChangesRunsTheCompileCheck(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.patch_schema_check")

	expected := 1
	if _, err := db.ReplaceSchema(ctx, name, []byte(`{"type":"object"}`), &expected, actor); err != nil {
		t.Fatalf("ReplaceSchema: %v", err)
	}

	refused := errors.New("refused by the compile check")
	_, err := db.ApplySchemaChanges(ctx, name, schemaChangeSet(t, 2,
		`{"op":"set","path":["type"],"was":"object","value":"nonsense"}`),
		func(*store.SchemaEnv, []byte) error { return refused }, actor)
	if !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the check's error", err)
	}
	read, err := db.LatestSchema(ctx, name)
	if err != nil {
		t.Fatalf("LatestSchema: %v", err)
	}
	if read.SchemaVersion != 2 {
		t.Errorf("schema version = %d, want 2: the refused save wrote a version", read.SchemaVersion)
	}
}

// changeSet builds a one-or-more change save from wire JSON, so the test bodies read like
// the request bodies the editor sends.
func changeSet(t *testing.T, base int, changes ...string) *store.ChangeSet {
	t.Helper()
	return decodeChangeSet(t, fmt.Sprintf(`{"base_revision":%d,"changes":[%s]}`, base, joinStrings(changes, ",")))
}

func schemaChangeSet(t *testing.T, base int, changes ...string) *store.ChangeSet {
	t.Helper()
	return decodeChangeSet(t, fmt.Sprintf(`{"base_schema_version":%d,"changes":[%s]}`, base, joinStrings(changes, ",")))
}

func decodeChangeSet(t *testing.T, raw string) *store.ChangeSet {
	t.Helper()
	var cs store.ChangeSet
	if err := json.Unmarshal([]byte(raw), &cs); err != nil {
		t.Fatalf("decode change set %s: %v", raw, err)
	}
	return &cs
}

func joinStrings(parts []string, sep string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += sep
		}
		out += p
	}
	return out
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// reflectJSONEqual compares a decoded JSON value with a document's meaning: key order and
// number formatting do not matter.
func reflectJSONEqual(got any, want string) bool {
	var wantValue any
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		return false
	}
	return jsonEqualForTest(got, wantValue)
}

func jsonEqualForTest(a, b any) bool {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			other, has := bv[k]
			if !has || !jsonEqualForTest(v, other) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonEqualForTest(av[i], bv[i]) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
}
