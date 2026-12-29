package rules

import (
	"strings"
	"testing"
)

// item_attrs in economy.rules: absent keeps today's three fields, present is the whole set, and a
// bad declaration fails the load with the field named.

func attrsDoc(itemAttrs string) map[string][]byte {
	extra := ""
	if itemAttrs != "" {
		extra = `,"item_attrs":` + itemAttrs
	}
	return map[string][]byte{NamespaceRules: []byte(
		`{"currencies":["coin"],"items":[{"id":"card","stackable":false}],` +
			`"classes":{"c":[{"currency":"coin","amount":1}]}` + extra + `}`)}
}

func TestItemAttrsAbsentIsTheDefaultThree(t *testing.T) {
	set, err := Load(attrsDoc(""), "1", "config")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(set.ItemAttrs().Names(), ","); got != "available_at,counter,level" {
		t.Errorf("names = %s, want the default three", got)
	}
	// A nil set (no rules loaded) behaves the same.
	var none *Set
	if got := strings.Join(none.ItemAttrs().Names(), ","); got != "available_at,counter,level" {
		t.Errorf("nil set names = %s", got)
	}
	// An explicit null is absent, not an empty declaration.
	set, err = Load(attrsDoc("null"), "1", "config")
	if err != nil || len(set.ItemAttrs().Names()) != 3 {
		t.Errorf("null declaration: %v %v", err, set)
	}
}

func TestItemAttrsPresentIsTheWholeSet(t *testing.T) {
	set, err := Load(attrsDoc(`{
		"level": {"type":"integer","min":0,"max":50,"description":"raised"},
		"durability": {"type":"integer","min":0,"max":100},
		"cooldown_until": {"type":"timestamp"}}`), "1", "config")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(set.ItemAttrs().Names(), ","); got != "cooldown_until,durability,level" {
		t.Errorf("names = %s", got)
	}
	if _, ok := set.ItemAttrs().Field("counter"); ok {
		t.Error("counter is accepted although the declaration does not name it")
	}

	set, err = Load(attrsDoc(`{}`), "1", "config")
	if err != nil || len(set.ItemAttrs().Names()) != 0 {
		t.Errorf("an empty declaration is no attributes: %v %v", err, set.ItemAttrs().Names())
	}
}

func TestItemAttrsLoadRefusals(t *testing.T) {
	cases := map[string]string{
		`{"Level":{"type":"integer"}}`:                              `name "Level"`,
		`{"xp":{"type":"text"}}`:                                    `item_attrs.xp: type "text"`,
		`{"xp":{}}`:                                                 "item_attrs.xp: type is required",
		`{"t":{"type":"timestamp","min":1}}`:                        "item_attrs.t: min and max apply to integer",
		`{"xp":{"type":"integer","min":3,"max":2}}`:                 "item_attrs.xp: min 3 is above max 2",
		`{"xp":{"type":"integer","maximum":2}}`:                     "unknown field",
		`{"xp":{"type":"integer","min":"0"}}`:                       "item_attrs",
		`{"xp":{"type":"integer","min":1.5}}`:                       "item_attrs",
		`{"xp":"integer"}`:                                          "item_attrs",
		`[]`:                                                        "item_attrs",
		`{"a":{"type":"x"},"b":{"type":"integer","min":9,"max":1}}`: "item_attrs.b: min 9 is above max 1",
	}
	for decl, want := range cases {
		_, err := Load(attrsDoc(decl), "1", "config")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want it to contain %q", decl, err, want)
		}
	}
	// Both problems of the last case are in the one error.
	_, err := Load(attrsDoc(`{"a":{"type":"x"},"b":{"type":"integer","min":9,"max":1}}`), "1", "config")
	if err == nil || !strings.Contains(err.Error(), "item_attrs.a") {
		t.Errorf("only one problem was reported: %v", err)
	}
}
