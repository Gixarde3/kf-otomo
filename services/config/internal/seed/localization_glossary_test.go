package seed_test

import (
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/seed"
)

// TestLocalizationGlossarySeed pins the glossary the localization-draft tool reads (design/45 §6):
// it loads, is server-only, its seeded draft validates, and the schema keeps it to game terms.
func TestLocalizationGlossarySeed(t *testing.T) {
	namespaces, err := seed.Load(seed.FS)
	if err != nil {
		t.Fatalf("Load(embedded): %v", err)
	}
	var ns *seed.Namespace
	for i := range namespaces {
		if namespaces[i].Name == "localization.glossary" {
			ns = &namespaces[i]
		}
	}
	if ns == nil {
		t.Fatal("no localization.glossary namespace")
	}
	if ns.Audience != "server" {
		t.Errorf("audience = %q, want server", ns.Audience)
	}
	compiled, err := schema.Compile(ns.Schema)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	for name, tc := range map[string]struct {
		doc string
		ok  bool
	}{
		"seeded draft": {string(ns.Draft), true},
		"terms":        {`{"source_language":"en","terms":[{"term":"Snowflake","translations":{"fr":"Flocon","pt-BR":"Floco"},"note":"event currency"},{"term":"Otomo","keep":true}]}`, true},
		"no source":    {`{"terms":[]}`, false},
		"empty term":   {`{"source_language":"en","terms":[{"term":""}]}`, false},
		"bad language": {`{"source_language":"en","terms":[{"term":"x","translations":{"french":"y"}}]}`, false},
		"extra field":  {`{"source_language":"en","terms":[{"term":"x","player":"someone"}]}`, false},
	} {
		issues, err := schema.Validate(compiled, []byte(tc.doc))
		if err != nil {
			t.Fatalf("%s: Validate: %v", name, err)
		}
		if (len(issues) == 0) != tc.ok {
			t.Errorf("%s: issues %v, want ok=%v", name, issues, tc.ok)
		}
	}
}
