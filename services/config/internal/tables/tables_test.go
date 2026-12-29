package tables_test

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/tables"
)

const units = `{
  "type": "object",
  "properties": {
    "rows": {
      "type": "array",
      "x-otomo-key": "id",
      "items": {
        "type": "object",
        "required": ["id"],
        "properties": {
          "id": { "type": "integer" },
          "name": { "type": "string" },
          "kind": { "type": "integer", "x-otomo-labels": { "1": "Fire" } },
          "abilityId": { "type": ["integer", "null"], "x-otomo-ref": { "namespace": "balance.abilities", "table": "/rows" } },
          "tags": { "type": "array", "items": { "type": "string", "x-otomo-ref": { "namespace": "balance.tags", "table": "/rows" } } }
        }
      }
    }
  }
}`

func read(t *testing.T, body string) (tables.Model, tables.Report) {
	t.Helper()
	return tables.Read([]byte(body))
}

func decode(t *testing.T, body string) any {
	t.Helper()
	doc, err := tables.Decode([]byte(body))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	return doc
}

func hasIssue(issues []schema.Issue, pointer, part string) bool {
	for _, is := range issues {
		if is.Pointer == pointer && strings.Contains(is.Message, part) {
			return true
		}
	}
	return false
}

func TestReadFindsTablesKeysAndRefs(t *testing.T) {
	m, rep := read(t, units)
	if len(rep.Errors) != 0 || len(rep.Warnings) != 0 {
		t.Fatalf("report = %+v, want clean", rep)
	}
	table, ok := m.TableAt("/rows")
	if !ok {
		t.Fatalf("no table at /rows: %+v", m.Tables)
	}
	if table.Key != "id" || table.KeyType != "integer" {
		t.Errorf("key = %q (%s), want id (integer)", table.Key, table.KeyType)
	}
	if len(m.Refs) != 2 {
		t.Fatalf("refs = %+v, want abilityId and tags", m.Refs)
	}
	got := map[string]string{}
	for _, r := range m.Refs {
		got[r.Pointer()] = r.Namespace + " " + r.Type
	}
	if got["/rows/*/abilityId"] != "balance.abilities integer" || got["/rows/*/tags/*"] != "balance.tags string" {
		t.Errorf("refs = %v", got)
	}
}

func TestReadRefusesBrokenKeywords(t *testing.T) {
	tests := []struct {
		name, body, pointer, part string
	}{
		{"key names no column",
			`{"properties":{"rows":{"type":"array","x-otomo-key":"nope","items":{"type":"object","properties":{"id":{"type":"integer"}}}}}}`,
			"/properties/rows/x-otomo-key", `"nope"`},
		{"key column is a number",
			`{"properties":{"rows":{"type":"array","x-otomo-key":"w","items":{"type":"object","properties":{"w":{"type":"number"}}}}}}`,
			"/properties/rows/x-otomo-key", "text or a whole number"},
		{"key is not a string",
			`{"properties":{"rows":{"type":"array","x-otomo-key":3,"items":{"type":"object","properties":{"id":{"type":"integer"}}}}}}`,
			"/properties/rows/x-otomo-key", "name of a column"},
		{"key on a scalar",
			`{"properties":{"id":{"type":"integer","x-otomo-key":"id"}}}`,
			"/properties/id/x-otomo-key", "only applies to an array of objects"},
		{"ref without a namespace",
			`{"properties":{"a":{"type":"integer","x-otomo-ref":{"table":"/rows"}}}}`,
			"/properties/a/x-otomo-ref/namespace", "namespace"},
		{"ref table is not a pointer",
			`{"properties":{"a":{"type":"integer","x-otomo-ref":{"namespace":"n","table":"rows"}}}}`,
			"/properties/a/x-otomo-ref/table", "JSON Pointer"},
		{"ref on a boolean",
			`{"properties":{"a":{"type":"boolean","x-otomo-ref":{"namespace":"n","table":"/rows"}}}}`,
			"/properties/a/x-otomo-ref", "text or a whole number"},
		{"integer labels that are not integers",
			`{"properties":{"a":{"type":"integer","x-otomo-labels":{"one":"One"}}}}`,
			"/properties/a/x-otomo-labels/one", "not a whole number"},
		{"labels on a boolean",
			`{"properties":{"a":{"type":"boolean","x-otomo-labels":{"true":"Yes"}}}}`,
			"/properties/a/x-otomo-labels", "labels apply"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, rep := read(t, tt.body)
			if !hasIssue(rep.Errors, tt.pointer, tt.part) {
				t.Errorf("errors = %+v, want one at %s containing %q", rep.Errors, tt.pointer, tt.part)
			}
		})
	}
}

func TestReadWarnsWithoutRefusing(t *testing.T) {
	_, rep := read(t, `{
	  "properties": {
	    "rows": {"type":"array","x-otomo-key":"id","items":{"type":"object","properties":{"id":{"type":"string"}}}},
	    "u": {"oneOf":[{"type":"integer","x-otomo-ref":{"namespace":"n","table":"/rows"}}]},
	    "x-otomo-ref": {"type":"string"}
	  }
	}`)
	if len(rep.Errors) != 0 {
		t.Fatalf("errors = %+v, want none", rep.Errors)
	}
	if !hasIssue(rep.Warnings, "/properties/rows/items/required", "not required") {
		t.Errorf("no warning about an optional key: %+v", rep.Warnings)
	}
	if !hasIssue(rep.Warnings, "/properties/u/oneOf/0/x-otomo-ref", "no effect here") {
		t.Errorf("no warning about a stray ref: %+v", rep.Warnings)
	}
	// A property named like a keyword is a name, not a keyword.
	for _, w := range rep.Warnings {
		if w.Pointer == "/properties/x-otomo-ref" {
			t.Errorf("a property name was taken for a keyword: %+v", w)
		}
	}
}

func TestKeyIssuesMarkEachRepeat(t *testing.T) {
	m, _ := read(t, units)
	doc := decode(t, `{"rows":[{"id":1},{"id":2},{"id":1.0},{"id":1},{"name":"no id"},{"id":"1"}]}`)
	issues := tables.KeyIssues(m, doc)
	if len(issues) != 2 {
		t.Fatalf("issues = %+v, want rows 2 and 3", issues)
	}
	if !hasIssue(issues, "/rows/2/id", "already used by /rows/0") || !hasIssue(issues, "/rows/3/id", "/rows/0") {
		t.Errorf("issues = %+v", issues)
	}
}

func TestKeyIssuesInNestedTables(t *testing.T) {
	m, rep := read(t, `{"properties":{"groups":{"type":"array","items":{"type":"object","properties":{
	  "rows":{"type":"array","x-otomo-key":"k","items":{"type":"object","required":["k"],"properties":{"k":{"type":"string"}}}}}}}}}`)
	if len(rep.Errors) != 0 {
		t.Fatalf("errors = %+v", rep.Errors)
	}
	doc := decode(t, `{"groups":[{"rows":[{"k":"a"},{"k":"b"}]},{"rows":[{"k":"a"},{"k":"a"}]}]}`)
	issues := tables.KeyIssues(m, doc)
	// Uniqueness is within one array, so "a" in two groups is fine.
	if len(issues) != 1 || issues[0].Pointer != "/groups/1/rows/1/k" {
		t.Errorf("issues = %+v, want only /groups/1/rows/1/k", issues)
	}
}

func TestRefIssues(t *testing.T) {
	m, _ := read(t, units)
	doc := decode(t, `{"rows":[{"id":1,"abilityId":10},{"id":2,"abilityId":11,"tags":["x","y"]},{"id":3,"abilityId":null}]}`)
	resolve := func(ref tables.Ref) tables.Target {
		switch ref.Namespace {
		case "balance.abilities":
			return tables.Target{Keys: map[string]bool{"n:10": true}}
		default:
			return tables.Target{Problem: ref.Namespace + " is not in this release"}
		}
	}
	issues := tables.RefIssues(m, doc, resolve)
	if !hasIssue(issues, "/rows/1/abilityId", "has the key 11") {
		t.Errorf("no issue for the dangling 11: %+v", issues)
	}
	if !hasIssue(issues, "/rows/*/tags/*", "not in this release") {
		t.Errorf("no issue for the unresolvable tags: %+v", issues)
	}
	if len(issues) != 2 {
		t.Errorf("issues = %+v, want exactly two (null is skipped, 10 resolves)", issues)
	}
}

func TestTargetProblem(t *testing.T) {
	target, _ := read(t, `{"properties":{
	  "rows":{"type":"array","x-otomo-key":"id","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string"}}}},
	  "plain":{"type":"array","items":{"type":"object","properties":{"id":{"type":"integer"}}}}}}`)
	ref := tables.Ref{Namespace: "t", Table: "/rows", Type: "string"}
	if p := tables.TargetProblem(ref, target); p != "" {
		t.Errorf("a matching ref has a problem: %s", p)
	}
	ref.Type = "integer"
	if p := tables.TargetProblem(ref, target); !strings.Contains(p, "could never match") {
		t.Errorf("type mismatch: %q", p)
	}
	ref.Table = "/plain"
	if p := tables.TargetProblem(ref, target); !strings.Contains(p, "has no x-otomo-key") {
		t.Errorf("unkeyed table: %q", p)
	}
	ref.Table = "/missing"
	if p := tables.TargetProblem(ref, target); !strings.Contains(p, "has no table at /missing") {
		t.Errorf("missing table: %q", p)
	}
}

func TestKeyOfKeepsLargeIntegersExact(t *testing.T) {
	doc := decode(t, `[9007199254740993, 9007199254740992, "9007199254740993"]`).([]any)
	a, _ := tables.KeyOf(doc[0])
	b, _ := tables.KeyOf(doc[1])
	c, _ := tables.KeyOf(doc[2])
	if a == b || a == c {
		t.Errorf("keys collide: %q %q %q", a, b, c)
	}
	if _, ok := tables.KeyOf(decode(t, `1.5`)); ok {
		t.Error("1.5 was accepted as a key")
	}
}
