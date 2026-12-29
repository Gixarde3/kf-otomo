package rules

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// exampleDir holds the example documents of design/33: an economy.rules with an `instances` block
// for nine items, and the gacha document whose pools drop them.
const exampleDir = "../../testdata/"

func readExample(t *testing.T, file string) []byte {
	t.Helper()
	raw, err := os.ReadFile(exampleDir + file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	return raw
}

// TestInstancesExampleDocumentsLoad: the example release loads as a whole, and the set answers the
// instance rules it declares.
func TestInstancesExampleDocumentsLoad(t *testing.T) {
	set, err := Load(map[string][]byte{
		NamespaceRules: readExample(t, "economy.rules.json"),
		NamespaceGacha: readExample(t, "economy.gacha.json"),
	}, "r1", "config")
	if err != nil {
		t.Fatalf("the example documents do not load: %v", err)
	}
	inst := set.Instances()
	if got := len(inst.Items()); got != 9 {
		t.Fatalf("instanced items = %d, want 9", got)
	}
	for _, id := range inst.Items() {
		it, ok := set.Item(id)
		if !ok || it.Stackable {
			t.Errorf("instanced item %q is not a declared possession", id)
		}
	}
	// Every pool of the example drops one instanced item for a cost in materials.
	for _, pool := range set.Pools() {
		if len(pool.Entries) != 1 || !inst.Instanced(pool.Entries[0].Item) {
			t.Errorf("pool %q does not drop one instanced item", pool.ID)
		}
	}
}

// TestInstancesAbsentBlockIsNoInstancedItems: a document without the block loads exactly as it
// always did, and the set's instance rules are an empty rule set rather than a nil to check for.
func TestInstancesAbsentBlockIsNoInstancedItems(t *testing.T) {
	set, err := LoadEnv("coin", `[{"id":"skin:1","stackable":false}]`, `{"c":[{"currency":"coin","amount":1}]}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if set.Instances().Instanced("skin:1") || len(set.Instances().Items()) != 0 {
		t.Error("a document with no instances block has instanced items")
	}
	var none *Set
	if none.Instances().Instanced("skin:1") {
		t.Error("a nil set has instanced items")
	}
}

// TestInstancesLoadRefusesTheWholeRelease: a problem in the block is a load failure of the release,
// reported with the field it is about, the same way a bad pool or a bad ceiling is.
func TestInstancesLoadRefusesTheWholeRelease(t *testing.T) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(readExample(t, "economy.rules.json"), &doc); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		edit func(inst map[string]any, doc map[string]json.RawMessage)
		want string
	}{
		"an instanced item that is stackable": {
			func(inst map[string]any, doc map[string]json.RawMessage) {
				items := inst["items"].(map[string]any)
				items["resource.fire_essence"] = items["spell.fireball"]
			},
			"instances.items.resource.fire_essence: is stackable"},
		"a field that item_attrs does not declare": {
			func(inst map[string]any, doc map[string]json.RawMessage) {
				inst["fields"].(map[string]any)["level"] = "rank"
			},
			`instances.fields.level: "rank" is not an attribute item_attrs declares`},
		"the default attributes, when the document declares none": {
			func(inst map[string]any, doc map[string]json.RawMessage) { delete(doc, "item_attrs") },
			`instances.fields.primary.kind: "main_kind" is not an attribute item_attrs declares`},
		"an unknown member": {
			func(inst map[string]any, doc map[string]json.RawMessage) { inst["reroll"] = true },
			`instances: json: unknown field "reroll"`},
	} {
		edited := map[string]json.RawMessage{}
		for k, v := range doc {
			edited[k] = v
		}
		var inst map[string]any
		if err := json.Unmarshal(doc["instances"], &inst); err != nil {
			t.Fatal(err)
		}
		tc.edit(inst, edited)
		raw, _ := json.Marshal(inst)
		edited["instances"] = raw
		body, _ := json.Marshal(edited)
		set, err := Load(map[string][]byte{NamespaceRules: body}, "r1", "config")
		if err == nil || set != nil {
			t.Errorf("%s: the release loaded", name)
			continue
		}
		if !strings.HasPrefix(err.Error(), "invalid economy rules: ") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v\nwant it to contain %q", name, err, tc.want)
		}
	}

	// A material a pool also spends, an item a class grants: none of that is the block's concern,
	// and a document that is fine without the block is not made worse by `instances: null`.
	edited := map[string]json.RawMessage{}
	for k, v := range doc {
		edited[k] = v
	}
	edited["instances"] = json.RawMessage("null")
	body, _ := json.Marshal(edited)
	set, err := Load(map[string][]byte{NamespaceRules: body}, "r1", "config")
	if err != nil || len(set.Instances().Items()) != 0 {
		t.Errorf("instances: null = %v, want a release with no instanced items", err)
	}
}
