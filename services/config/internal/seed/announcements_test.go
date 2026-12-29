package seed_test

import (
	"io/fs"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/nsrules"
	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/seed"
)

// The adminui preset (src/config/presets/announcements.ts) and this seed describe the same
// schema. services/adminui/tests/unit/announcementsSeedParity.test.ts reads this
// schema.json and fails if the preset differs, so the two cannot drift; this file covers
// the Go half.

// TestAnnouncementsSeed pins what the seed ships: a client namespace, an empty (valid)
// list, and a schema that enforces the field rules a composer relies on.
func TestAnnouncementsSeed(t *testing.T) {
	rawSchema, err := fs.ReadFile(seed.FS, "announcements/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := schema.Compile(rawSchema)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	draft, err := fs.ReadFile(seed.FS, "announcements/draft.json")
	if err != nil {
		t.Fatal(err)
	}
	if issues, err := schema.Validate(compiled, draft); err != nil || len(issues) != 0 {
		t.Fatalf("seeded draft: issues %v, err %v", issues, err)
	}
	if issues := nsrules.Announcements(draft); len(issues) != 0 {
		t.Fatalf("seeded draft breaks the namespace rules: %v", issues)
	}

	namespaces, err := seed.Load(seed.FS)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, ns := range namespaces {
		if ns.Name == "announcements" {
			found = true
			if ns.Audience != "client" {
				t.Errorf("audience = %q, want client", ns.Audience)
			}
		}
	}
	if !found {
		t.Fatal("announcements is not in the embedded seed")
	}

	row := `{"id":"a","locale":"en","title":"T","body":"B","published":true,"order":1`
	cases := []struct {
		name string
		doc  string
		ok   bool
	}{
		{"valid row", `{"announcements":[` + row + `}]}`, true},
		{"null window", `{"announcements":[` + row + `,"starts_at":null,"ends_at":null}]}`, true},
		{"bad id", `{"announcements":[{"id":"Bad Id","locale":"en","title":"T","body":"B","published":true,"order":1}]}`, false},
		{"bad locale", `{"announcements":[{"id":"a","locale":"English","title":"T","body":"B","published":true,"order":1}]}`, false},
		{"empty title", `{"announcements":[{"id":"a","locale":"en","title":"","body":"B","published":true,"order":1}]}`, false},
		{"order out of range", `{"announcements":[{"id":"a","locale":"en","title":"T","body":"B","published":true,"order":10000}]}`, false},
		{"unknown field", `{"announcements":[` + row + `,"extra":1}]}`, false},
		{"missing published", `{"announcements":[{"id":"a","locale":"en","title":"T","body":"B","order":1}]}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			issues, err := schema.Validate(compiled, []byte(c.doc))
			if err != nil {
				t.Fatal(err)
			}
			if got := len(issues) == 0; got != c.ok {
				t.Errorf("valid = %v, want %v (%v)", got, c.ok, issues)
			}
		})
	}
}

// TestAnnouncementsSchemaCannotSeeCrossFieldRules documents why nsrules exists: a window
// that ends before it starts, and a repeated (id, locale), are valid against the schema.
func TestAnnouncementsSchemaCannotSeeCrossFieldRules(t *testing.T) {
	rawSchema, _ := fs.ReadFile(seed.FS, "announcements/schema.json")
	compiled, err := schema.Compile(rawSchema)
	if err != nil {
		t.Fatal(err)
	}
	doc := []byte(`{"announcements":[
	 {"id":"a","locale":"en","title":"T","body":"B","published":true,"order":1,"starts_at":"2026-02-01T00:00:00Z","ends_at":"2026-01-01T00:00:00Z"},
	 {"id":"a","locale":"en","title":"T","body":"B","published":true,"order":1}]}`)
	if issues, err := schema.Validate(compiled, doc); err != nil || len(issues) != 0 {
		t.Fatalf("schema issues %v, err %v", issues, err)
	}
	if got := nsrules.Announcements(doc); len(got) != 2 {
		t.Fatalf("nsrules issues = %v, want 2", got)
	}
}
