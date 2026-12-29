package seed_test

import (
	"encoding/json"
	"io/fs"
	"strconv"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/seed"
)

// TestSessionLoadoutSeed pins the contract Session's loadout parser reads
// (services/session/internal/loadout.ParseRules). That package is internal to another
// module, so the parser cannot be imported here; the draft is instead checked against
// each rule the parser enforces (at least one version, versions numbered from 1 without
// leading zeros, active_version one of them, every version a compilable schema object),
// and the schema is checked to refuse what the parser refuses.
func TestSessionLoadoutSeed(t *testing.T) {
	namespaces, err := seed.Load(seed.FS)
	if err != nil {
		t.Fatalf("Load(embedded): %v", err)
	}
	var found *seed.Namespace
	for i := range namespaces {
		if namespaces[i].Name == "session.loadout" {
			found = &namespaces[i]
		}
	}
	if found == nil {
		t.Fatalf("Load returned %v, no session.loadout", namespaceNames(namespaces))
	}
	if found.Audience != "server" {
		t.Errorf("audience = %q, want server", found.Audience)
	}

	rawSchema, err := fs.ReadFile(seed.FS, "session.loadout/schema.json")
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	compiled, err := schema.Compile(rawSchema)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	draft, err := fs.ReadFile(seed.FS, "session.loadout/draft.json")
	if err != nil {
		t.Fatalf("read draft: %v", err)
	}
	if issues, err := schema.Validate(compiled, draft); err != nil || len(issues) != 0 {
		t.Fatalf("seeded draft: issues %v, err %v", issues, err)
	}

	// The parser's own rules, applied to the draft.
	var doc struct {
		ActiveVersion   int                        `json:"active_version"`
		LifetimeSeconds int                        `json:"lifetime_seconds"`
		ReadyPolicy     string                     `json:"ready_policy"`
		Versions        map[string]json.RawMessage `json:"versions"`
	}
	if err := json.Unmarshal(draft, &doc); err != nil {
		t.Fatalf("unmarshal draft: %v", err)
	}
	if len(doc.Versions) == 0 {
		t.Fatal("draft defines no versions: Session refuses such a document")
	}
	if _, ok := doc.Versions[strconv.Itoa(doc.ActiveVersion)]; !ok {
		t.Errorf("active_version %d is not a defined version", doc.ActiveVersion)
	}
	for k, v := range doc.Versions {
		if n, err := strconv.Atoi(k); err != nil || n < 1 || strconv.Itoa(n) != k {
			t.Errorf("version key %q is not a whole number from 1", k)
		}
		if _, err := schema.Compile(v); err != nil {
			t.Errorf("version %s does not compile as a schema: %v", k, err)
		}
	}
	if doc.LifetimeSeconds != 0 {
		t.Errorf("lifetime_seconds = %d, want 0 (a loadout never expires)", doc.LifetimeSeconds)
	}
	if doc.ReadyPolicy != "free" {
		t.Errorf("ready_policy = %q, want free", doc.ReadyPolicy)
	}
	// The draft constrains a loadout to nothing beyond being an object.
	vs, err := schema.Compile(doc.Versions["1"])
	if err != nil {
		t.Fatalf("Compile version 1: %v", err)
	}
	if issues, err := schema.Validate(vs, json.RawMessage(`{"anything":[1,"two"]}`)); err != nil || len(issues) != 0 {
		t.Errorf("version 1 refuses an arbitrary object: issues %v, err %v", issues, err)
	}
	if issues, err := schema.Validate(vs, json.RawMessage(`[]`)); err != nil || len(issues) == 0 {
		t.Errorf("version 1 accepts a non-object: issues %v, err %v", issues, err)
	}

	cases := []struct {
		name   string
		mutate func(doc map[string]any)
	}{
		{"unknown top-level key", func(d map[string]any) { d["colour"] = "red" }},
		{"unknown ready_policy", func(d map[string]any) { d["ready_policy"] = "sticky" }},
		{"ready_policy wrong case", func(d map[string]any) { d["ready_policy"] = "Lock" }},
		{"missing active_version", func(d map[string]any) { delete(d, "active_version") }},
		{"missing versions", func(d map[string]any) { delete(d, "versions") }},
		{"no versions", func(d map[string]any) { d["versions"] = map[string]any{} }},
		{"active_version zero", func(d map[string]any) { d["active_version"] = 0 }},
		{"active_version fractional", func(d map[string]any) { d["active_version"] = 1.5 }},
		{"negative lifetime", func(d map[string]any) { d["lifetime_seconds"] = -1 }},
		{"lifetime past a year", func(d map[string]any) { d["lifetime_seconds"] = 366*24*60*60 + 1 }},
		{"lifetime as a string", func(d map[string]any) { d["lifetime_seconds"] = "2h" }},
		{"version key zero", func(d map[string]any) { obj(d, "versions")["0"] = map[string]any{} }},
		{"version key with leading zero", func(d map[string]any) { obj(d, "versions")["01"] = map[string]any{} }},
		{"version key not a number", func(d map[string]any) { obj(d, "versions")["latest"] = map[string]any{} }},
		{"non-object version schema", func(d map[string]any) { obj(d, "versions")["1"] = "object" }},
		{"boolean version schema", func(d map[string]any) { obj(d, "versions")["1"] = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d map[string]any
			if err := json.Unmarshal(draft, &d); err != nil {
				t.Fatal(err)
			}
			tc.mutate(d)
			b, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			issues, err := schema.Validate(compiled, b)
			if err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if len(issues) == 0 {
				t.Errorf("schema accepted %s", b)
			}
		})
	}

	// The documentation example is a document the schema accepts.
	var withExamples struct {
		Examples []json.RawMessage `json:"examples"`
	}
	if err := json.Unmarshal(rawSchema, &withExamples); err != nil {
		t.Fatal(err)
	}
	if len(withExamples.Examples) == 0 {
		t.Fatal("schema carries no examples")
	}
	for i, ex := range withExamples.Examples {
		if issues, err := schema.Validate(compiled, ex); err != nil || len(issues) != 0 {
			t.Errorf("example %d: issues %v, err %v", i, issues, err)
		}
	}
}
