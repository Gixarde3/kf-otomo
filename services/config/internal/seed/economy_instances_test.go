package seed_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/seed"
)

// economyExample is the Economy service's example economy.rules document with an `instances`
// block (design 33). Economy owns the block's meaning and Config ships the schema a publish is
// checked against, so the two can drift; this test is what notices, from Config's side, the way
// Economy's TestSeedDraftLoadsAsEconomyRules notices from the other.
const economyExample = "../../../economy/testdata/economy.rules.json"

// TestEconomyRulesSchemaAcceptsInstances: the seeded schema admits a document that declares
// instanced items, and refuses the mistakes the schema can see: an unknown member and a kind that
// is not named by a number.
func TestEconomyRulesSchemaAcceptsInstances(t *testing.T) {
	raw, err := os.ReadFile(economyExample)
	if os.IsNotExist(err) {
		t.Skip("the economy module is not beside this one")
	}
	if err != nil {
		t.Fatal(err)
	}
	namespaces, err := seed.Load(seed.FS)
	if err != nil {
		t.Fatalf("Load(embedded): %v", err)
	}
	var rules *seed.Namespace
	for i := range namespaces {
		if namespaces[i].Name == "economy.rules" {
			rules = &namespaces[i]
		}
	}
	if rules == nil {
		t.Fatalf("Load returned %v, no economy.rules", namespaceNames(namespaces))
	}
	compiled, err := schema.Compile(rules.Schema)
	if err != nil {
		t.Fatalf("Compile(economy.rules): %v", err)
	}
	issues, err := schema.Validate(compiled, raw)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("the example document does not validate: %s at %s", issues[0].Message, issues[0].Pointer)
	}

	for name, edit := range map[string]func(inst map[string]any){
		"an unknown member":    func(inst map[string]any) { inst["reroll"] = true },
		"a kind without a max": func(inst map[string]any) { delete(inst["kinds"].(map[string]any)["5"].(map[string]any), "max") },
		"a kind named by a word": func(inst map[string]any) {
			kinds := inst["kinds"].(map[string]any)
			kinds["steam"] = kinds["51"]
		},
		"a start band of three numbers": func(inst map[string]any) {
			inst["kinds"].(map[string]any)["5"].(map[string]any)["start"] = []any{1, 2, 3}
		},
		"an item with no primary": func(inst map[string]any) {
			delete(inst["items"].(map[string]any)["spell.fireball"].(map[string]any), "primary")
		},
	} {
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		edit(doc["instances"].(map[string]any))
		body, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		issues, err := schema.Validate(compiled, body)
		if err != nil {
			t.Fatalf("%s: Validate: %v", name, err)
		}
		if len(issues) == 0 {
			t.Errorf("%s: the schema accepted it", name)
		}
	}
}
