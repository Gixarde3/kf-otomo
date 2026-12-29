package store_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/store"
)

// The merge rule, without a Postgres: design/18-concurrent-editing.md §2.1. Everything
// here is a property of two documents and a change set, which is why the engine takes no
// pool. The scenarios are the acceptance criteria of CFG-G2 and UI-37 as they read to a
// person: two editors changing different fields of one row both save; a row deleted by one
// and edited by the other conflicts even when the value at that position now matches; two
// people adding rows to one array conflict.

// parseChangeSet decodes a change set from its wire JSON, so the tests exercise the same
// decoder the save endpoint uses.
func parseChangeSet(t *testing.T, raw string) *store.ChangeSet {
	t.Helper()
	var cs store.ChangeSet
	if err := json.Unmarshal([]byte(raw), &cs); err != nil {
		t.Fatalf("decode change set: %v\n%s", err, raw)
	}
	return &cs
}

// assertJSON compares two documents as JSON values: key order and number formatting are
// irrelevant, which is what "the merged document equals" means.
func assertJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatalf("merged document is not JSON: %v\n%s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("expected document is not JSON: %v\n%s", err, want)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Errorf("merged document =\n%s\nwant\n%s", got, want)
	}
}

// apply runs one change set against current with the given moved arrays.
func apply(t *testing.T, current, changeSet string, moved ...string) *store.SaveResult {
	t.Helper()
	moves := store.ArrayMoves{}
	for _, pointer := range moved {
		moves.Add(pointer)
	}
	result, err := store.ApplyChangeSet([]byte(current), parseChangeSet(t, changeSet), moves)
	if err != nil {
		t.Fatalf("ApplyChangeSet: %v", err)
	}
	return result
}

// TestDisjointElementEditsMerge is the case that motivated the design: a colleague saved
// a different property while this editor was typing, and both edits survive.
func TestDisjointElementEditsMerge(t *testing.T) {
	current := `{"level":3,"title":"start","speed":1.5}`
	changes := `{"base_revision":4,"changes":[
		{"op":"set","path":["title"],"was":"start","value":"start here"},
		{"op":"set","path":["speed"],"was":1.5,"value":1.75}
	]}`

	result := apply(t, current, changes)
	if !result.Applied {
		t.Fatalf("conflicts = %+v, want none", result.Conflicts)
	}
	assertJSON(t, result.Body, `{"level":3,"title":"start here","speed":1.75}`)
}

// TestNestedElementEditKeepsSiblings is §2.1's cell-by-cell rule one level down: changing
// one property of one object does not replace the object.
func TestNestedElementEditKeepsSiblings(t *testing.T) {
	current := `{"units":[{"name":"Warden","hp":10,"damage":2}],"other":true}`
	changes := `{"base_revision":2,"changes":[
		{"op":"set","path":["units",0,"damage"],"was":2,"value":3}
	]}`

	result := apply(t, current, changes)
	if !result.Applied {
		t.Fatalf("conflicts = %+v, want none", result.Conflicts)
	}
	assertJSON(t, result.Body, `{"units":[{"name":"Warden","hp":10,"damage":3}],"other":true}`)
}

// TestTwoEditorsInOneRowBothSave is CFG-G2's first acceptance criterion, at row level: one
// editor changed `hp`, the colleague already changed `name`, and the two do not collide
// because the edits name different elements.
func TestTwoEditorsInOneRowBothSave(t *testing.T) {
	// The colleague's `name` change is already in the current document; our change
	// still carries the `name` it loaded, but only edits `hp`.
	current := `{"units":[{"name":"Warden II","hp":10}]}`
	changes := `{"base_revision":5,"changes":[
		{"op":"set","path":["units",0,"hp"],"was":10,"value":12}
	]}`

	result := apply(t, current, changes)
	if !result.Applied {
		t.Fatalf("conflicts = %+v, want none", result.Conflicts)
	}
	assertJSON(t, result.Body, `{"units":[{"name":"Warden II","hp":12}]}`)
}

// TestSameElementWithDifferentValueConflicts: both editors changed the same value, so the
// refused one gets the current value and who changed it.
func TestSameElementWithDifferentValueConflicts(t *testing.T) {
	current := `{"units":[{"damage":0.75}]}`
	changes := `{"base_revision":2,"changes":[
		{"op":"set","path":["units",0,"damage"],"was":0.5,"value":0.6}
	]}`

	result := apply(t, current, changes)
	if result.Applied {
		t.Fatalf("applied, want a conflict: %s", result.Body)
	}
	if len(result.Conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want 1", result.Conflicts)
	}
	got := result.Conflicts[0]
	if got.Op != store.OpSet || len(got.Path) != 3 || got.Path[1].Index != 0 {
		t.Errorf("conflict path = %+v, want /units/0/damage", got.Path)
	}
	if !got.Current.Present {
		t.Fatal("conflict has no current value")
	}
	if current, ok := got.Current.JSON.(json.Number); !ok || current.String() != "0.75" {
		t.Errorf("conflict current = %#v, want 0.75", got.Current.JSON)
	}
}

// TestAddCreatesAPropertyAndConflictsWhenItAppears: an add says "there was nothing here",
// so a colleague who added the same property first is a conflict, not an overwrite.
func TestAddCreatesAPropertyAndConflictsWhenItAppears(t *testing.T) {
	changes := `{"base_revision":2,"changes":[
		{"op":"add","path":["units",0,"nickname"],"value":"W"}
	]}`

	result := apply(t, `{"units":[{"name":"Warden"}]}`, changes)
	if !result.Applied {
		t.Fatalf("conflicts = %+v, want none", result.Conflicts)
	}
	assertJSON(t, result.Body, `{"units":[{"name":"Warden","nickname":"W"}]}`)

	conflicted := apply(t, `{"units":[{"name":"Warden","nickname":"Ana"}]}`, changes)
	if conflicted.Applied {
		t.Fatal("add applied over an existing property")
	}
	if !conflicted.Conflicts[0].Current.Present ||
		conflicted.Conflicts[0].Current.JSON != "Ana" {
		t.Errorf("conflict current = %#v, want Ana", conflicted.Conflicts[0].Current)
	}
}

// TestRemoveDeletesOnlyWhileTheValueMatches: a remove is a compare-and-delete, so a
// colleague's new value keeps the property.
func TestRemoveDeletesOnlyWhileTheValueMatches(t *testing.T) {
	changes := `{"base_revision":2,"changes":[
		{"op":"remove","path":["legacy"],"was":true}
	]}`

	result := apply(t, `{"legacy":true,"level":2}`, changes)
	if !result.Applied {
		t.Fatalf("conflicts = %+v, want none", result.Conflicts)
	}
	assertJSON(t, result.Body, `{"level":2}`)

	conflicted := apply(t, `{"legacy":false,"level":2}`, changes)
	if conflicted.Applied {
		t.Fatal("remove applied over a changed value")
	}
}

// TestTwoEditorsAddingRowsConflict is the documented limitation (E3): adding rows changes
// the array as a whole, so the second save is one whole-array conflict rather than an
// automatic merge.
func TestTwoEditorsAddingRowsConflict(t *testing.T) {
	// The colleague already appended a row; our whole-array set still carries the array
	// we loaded.
	current := `{"conditions":[{"name":"Bleed"},{"name":"Burn"}]}`
	changes := `{"base_revision":4,"changes":[
		{"op":"set","path":["conditions"],"was":[{"name":"Bleed"}],"value":[{"name":"Bleed"},{"name":"Poison"}]}
	]}`

	result := apply(t, current, changes)
	if result.Applied {
		t.Fatal("second row addition applied, want one whole-array conflict")
	}
	if !result.Conflicts[0].WholeArray {
		t.Error("conflict is not tagged whole-array")
	}
	if !result.Conflicts[0].Was.Present || !result.Conflicts[0].Current.Present {
		t.Error("a whole-array conflict must carry both arrays for the merge editor")
	}
}

// TestRowDeletedThenEditedConflicts is CFG-G2's subtle case: the position still holds an
// equal value, but the array moved, so the edit cannot be trusted to name the same row.
func TestRowDeletedThenEditedConflicts(t *testing.T) {
	// Base was [{"name":"Bleed"},{"name":"Burn"}]. A colleague deleted the first row,
	// so position 0 now holds Burn.
	current := `{"conditions":[{"name":"Burn"}]}`
	changes := `{"base_revision":7,"changes":[
		{"op":"set","path":["conditions",0,"name"],"was":"Bleed","value":"Bleeding"}
	]}`

	// Without the log's knowledge that the array moved, rule 1 alone catches this. With
	// it, the same change against a document where the position happens to hold an
	// equal value is still refused, which is the case worth asserting.
	sameValue := `{"conditions":[{"name":"Bleed"}]}`
	result := apply(t, sameValue, changes, "/conditions")
	if result.Applied {
		t.Fatal("edit applied under an array that moved, want a conflict")
	}
	if len(result.Conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want 1", result.Conflicts)
	}
	if result.Conflicts[0].Reason == "" {
		t.Error("conflict carries no reason")
	}

	// And the plain case, where the value itself moved: also a conflict.
	if apply(t, current, changes, "/conditions").Applied {
		t.Fatal("edit applied over a deleted row, want a conflict")
	}
}

// TestSiblingArrayDoesNotConflict: a whole-array change to one array says nothing about
// another, so edits under an untouched array still merge.
func TestSiblingArrayDoesNotConflict(t *testing.T) {
	current := `{"abilities":[{"value":1}],"conditions":[]}`
	changes := `{"base_revision":3,"changes":[
		{"op":"set","path":["abilities",0,"value"],"was":1,"value":2}
	]}`

	result := apply(t, current, changes, "/conditions")
	if !result.Applied {
		t.Fatalf("conflicts = %+v, want none", result.Conflicts)
	}
	assertJSON(t, result.Body, `{"abilities":[{"value":2}],"conditions":[]}`)
}

// TestNothingAppliesWhenOneChangeConflicts is E4: a save is all or nothing, including the
// changes that would have held.
func TestNothingAppliesWhenOneChangeConflicts(t *testing.T) {
	current := `{"a":1,"b":2}`
	changes := `{"base_revision":2,"changes":[
		{"op":"set","path":["a"],"was":1,"value":10},
		{"op":"set","path":["b"],"was":99,"value":20}
	]}`

	result := apply(t, current, changes)
	if result.Applied {
		t.Fatal("partially applied a change set")
	}
	if result.Body != nil {
		t.Errorf("body = %s, want nil on conflict", result.Body)
	}
	if len(result.Conflicts) != 1 || result.Conflicts[0].Index != 1 {
		t.Errorf("conflicts = %+v, want the second change only", result.Conflicts)
	}
}

// TestAbsentAndNullAreDifferent: a property that is not there and one that is null are
// different states, so an edit that loaded one does not hold against the other.
func TestAbsentAndNullAreDifferent(t *testing.T) {
	setNull := `{"base_revision":1,"changes":[{"op":"set","path":["x"],"was":null,"value":1}]}`
	if apply(t, `{"y":2}`, setNull).Applied {
		t.Error("a null-loaded set applied where the property is absent")
	}

	addX := `{"base_revision":1,"changes":[{"op":"add","path":["x"],"value":1}]}`
	if apply(t, `{"x":null}`, addX).Applied {
		t.Error("an add applied where the property is explicitly null")
	}
}

// TestNumbersComparedByValue: 1 and 1.0 are the same number to a JSON document, so a
// change loaded at 1 still holds where the store holds 1.0.
func TestNumbersComparedByValue(t *testing.T) {
	changes := `{"base_revision":1,"changes":[{"op":"set","path":["n"],"was":1,"value":2}]}`
	result := apply(t, `{"n":1.0}`, changes)
	if !result.Applied {
		t.Fatalf("conflicts = %+v, want none: 1 and 1.0 are the same value", result.Conflicts)
	}
}

// TestChangeSetRejectsMalformedChanges covers the decoder: a change the rule cannot read
// fails the whole request instead of half-applying.
func TestChangeSetRejectsMalformedChanges(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{"unknown op", `{"base_revision":1,"changes":[{"op":"replace","path":["a"],"value":1}]}`},
		{"missing op", `{"base_revision":1,"changes":[{"path":["a"],"value":1}]}`},
		{"missing path", `{"base_revision":1,"changes":[{"op":"set","value":1}]}`},
		{"fractional index", `{"base_revision":1,"changes":[{"op":"set","path":["a",1.5],"value":1}]}`},
		{"negative index", `{"base_revision":1,"changes":[{"op":"set","path":["a",-1],"value":1}]}`},
		{"object segment", `{"base_revision":1,"changes":[{"op":"set","path":[{"a":1}],"value":1}]}`},
		{"set without value", `{"base_revision":1,"changes":[{"op":"set","path":["a"],"was":1}]}`},
		{"add with was", `{"base_revision":1,"changes":[{"op":"add","path":["a"],"was":null,"value":1}]}`},
		{"remove without was", `{"base_revision":1,"changes":[{"op":"remove","path":["a"]}]}`},
		{"remove with value", `{"base_revision":1,"changes":[{"op":"remove","path":["a"],"was":1,"value":2}]}`},
		{"remove root", `{"base_revision":1,"changes":[{"op":"remove","path":[],"was":{}}]}`},
		{"remove array element", `{"base_revision":1,"changes":[{"op":"remove","path":["a",0],"was":1}]}`},
		{"unknown member", `{"base_revision":1,"changes":[{"op":"set","path":["a"],"value":1,"from":2}]}`},
		{"no changes", `{"base_revision":1}`},
		{"both bases", `{"base_revision":1,"base_schema_version":1,"changes":[]}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cs store.ChangeSet
			if err := json.Unmarshal([]byte(tt.raw), &cs); err == nil {
				t.Fatalf("decoded %s, want an error", tt.raw)
			}
		})
	}
}

// TestChangeSetAcceptsBothBaseSpellings: a draft save carries base_revision, a schema save
// base_schema_version (§2.6).
func TestChangeSetAcceptsBothBaseSpellings(t *testing.T) {
	var draft store.ChangeSet
	if err := json.Unmarshal([]byte(`{"base_revision":4,"changes":[{"op":"set","path":["a"],"value":1}]}`), &draft); err != nil {
		t.Fatalf("draft change set: %v", err)
	}
	if draft.BaseRevision != 4 || draft.BaseSchemaVersion != 0 {
		t.Errorf("draft bases = %d/%d, want 4/0", draft.BaseRevision, draft.BaseSchemaVersion)
	}

	var schemaSave store.ChangeSet
	if err := json.Unmarshal([]byte(`{"base_schema_version":2,"changes":[{"op":"set","path":["a"],"value":1}]}`), &schemaSave); err != nil {
		t.Fatalf("schema change set: %v", err)
	}
	if schemaSave.BaseSchemaVersion != 2 || schemaSave.BaseRevision != 0 {
		t.Errorf("schema bases = %d/%d, want 0/2", schemaSave.BaseRevision, schemaSave.BaseSchemaVersion)
	}
}

// TestDiffChangesIsTheInverseOfApply is UI-37's round-trip property: applying the change
// set between two documents to the first gives the second. It is the rule the editor's
// changeSet() mirrors on the client.
func TestDiffChangesIsTheInverseOfApply(t *testing.T) {
	documents := []string{
		`{}`,
		`{"a":1}`,
		`{"a":1,"b":{"c":[1,2,3]}}`,
		`{"a":2,"b":{"c":[1,2,3]},"d":null}`,
		`{"a":1,"b":{"c":[1,2]}}`,
		`{"units":[{"name":"Warden","hp":10},{"name":"Scout","hp":4}],"tags":["x"]}`,
		`{"units":[{"name":"Warden","hp":12},{"name":"Scout","hp":4}],"tags":["x","y"]}`,
		`{"units":[]}`,
		`{"n":1.0,"s":"x","t":true}`,
		`{"n":1,"s":"x","t":false}`,
	}

	for i, from := range documents {
		for j, to := range documents {
			t.Run(fmt.Sprintf("%d_to_%d", i, j), func(t *testing.T) {
				changes, err := store.DiffChanges([]byte(from), []byte(to))
				if err != nil {
					t.Fatalf("DiffChanges: %v", err)
				}
				result, err := store.ApplyChangeSet([]byte(from), &store.ChangeSet{Changes: changes}, store.ArrayMoves{})
				if err != nil {
					t.Fatalf("ApplyChangeSet: %v", err)
				}
				if !result.Applied {
					t.Fatalf("diff of %s -> %s did not apply: %+v", from, to, result.Conflicts)
				}
				assertJSON(t, result.Body, to)
			})
		}
	}
}

// TestDiffChangesArrayRules: an array of the same length gives element changes, a longer or
// shorter one gives exactly one whole-array set — the shape the editor must send too.
func TestDiffChangesArrayRules(t *testing.T) {
	sameLength, err := store.DiffChanges(
		[]byte(`{"units":[{"hp":10},{"hp":4}]}`),
		[]byte(`{"units":[{"hp":12},{"hp":4}]}`))
	if err != nil {
		t.Fatalf("DiffChanges: %v", err)
	}
	if len(sameLength) != 1 || sameLength[0].Path[0].Key != "units" || !sameLength[0].Path[1].IsIndex {
		t.Fatalf("changes = %+v, want one element change inside units", sameLength)
	}
	if sameLength[0].IsWholeArray() {
		t.Error("a same-length array edit was tagged whole-array")
	}

	longer, err := store.DiffChanges(
		[]byte(`{"units":[{"hp":10}]}`),
		[]byte(`{"units":[{"hp":10},{"hp":4}]}`))
	if err != nil {
		t.Fatalf("DiffChanges: %v", err)
	}
	if len(longer) != 1 || !longer[0].IsWholeArray() {
		t.Fatalf("changes = %+v, want one whole-array set", longer)
	}
	if longer[0].Pointer() != "/units" {
		t.Errorf("whole-array path = %q, want /units", longer[0].Pointer())
	}
}

// TestPointerEscapes: the save log and the audit feed carry pointers, so a key with a slash
// or a tilde has to survive the round trip into the message.
func TestPointerEscapes(t *testing.T) {
	changes, err := store.DiffChanges([]byte(`{}`), []byte(`{"a/b":1,"c~d":2}`))
	if err != nil {
		t.Fatalf("DiffChanges: %v", err)
	}
	got := store.Pointers(changes)
	want := []string{"/a~1b", "/c~0d"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pointers = %v, want %v", got, want)
	}
}
