package schema

import (
	"encoding/json"
	"strings"
	"testing"
)

const good = `{"events": {"level_complete": {"props": {
  "mode":    {"type": "enum", "values": ["casual", "ranked"]},
  "seconds": {"type": "int",  "min": 0, "max": 86400},
  "ratio":   {"type": "float", "min": 0, "max": 1},
  "won":     {"type": "bool"},
  "map":     {"type": "string", "max": 8}
}}, "menu.open": {}}}`

func TestParseAcceptsAGoodSchema(t *testing.T) {
	s, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if !s.Allowed("level_complete") || !s.Allowed("menu.open") || s.Allowed("other") {
		t.Error("Allowed disagrees with the document")
	}
}

func TestEmptyAndNilAllowNothing(t *testing.T) {
	var nilSchema *Schema
	for _, s := range []*Schema{nilSchema, Empty()} {
		if s.Allowed("anything") {
			t.Error("an empty schema allowed an event")
		}
	}
	if s, err := Load(""); err != nil || s.Allowed("x") {
		t.Errorf("Load(\"\") = %v, %v", s, err)
	}
}

func TestParseRefusesWhatWouldBeUnbounded(t *testing.T) {
	cases := map[string]string{
		"unbounded int":        `{"events":{"e":{"props":{"n":{"type":"int"}}}}}`,
		"unbounded float":      `{"events":{"e":{"props":{"n":{"type":"float","min":0}}}}}`,
		"min over max":         `{"events":{"e":{"props":{"n":{"type":"int","min":5,"max":1}}}}}`,
		"string with no cap":   `{"events":{"e":{"props":{"s":{"type":"string"}}}}}`,
		"string cap too large": `{"events":{"e":{"props":{"s":{"type":"string","max":65}}}}}`,
		"enum with no values":  `{"events":{"e":{"props":{"s":{"type":"enum"}}}}}`,
		"enum value bad":       `{"events":{"e":{"props":{"s":{"type":"enum","values":["Has Space"]}}}}}`,
		"enum duplicate":       `{"events":{"e":{"props":{"s":{"type":"enum","values":["a","a"]}}}}}`,
		"unknown type":         `{"events":{"e":{"props":{"s":{"type":"blob"}}}}}`,
		"bad event name":       `{"events":{"Has-Caps":{}}}`,
		"bad prop name":        `{"events":{"e":{"props":{"Bad":{"type":"bool"}}}}}`,
		"unknown field":        `{"events":{"e":{}},"extra":1}`,
		"not json":             `nope`,
	}
	for name, doc := range cases {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted %s", name, doc)
		}
	}
	var b strings.Builder
	b.WriteString(`{"events":{`)
	for i := 0; i <= MaxEvents; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"e` + string(rune('a'+i%26)) + strings.Repeat("x", i/26) + `":{}`)
	}
	b.WriteString(`}}`)
	if _, err := Parse([]byte(b.String())); err == nil {
		t.Error("a schema with more than MaxEvents events was accepted")
	}
	props := `{"events":{"e":{"props":{`
	for i := 0; i < 9; i++ {
		if i > 0 {
			props += ","
		}
		props += `"p` + string(rune('a'+i)) + `":{"type":"bool"}`
	}
	if _, err := Parse([]byte(props + `}}}}`)); err == nil {
		t.Error("an event with more than MaxPropsPerType props was accepted")
	}
}

func raw(m map[string]string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for k, v := range m {
		out[k] = json.RawMessage(v)
	}
	return out
}

func TestFilterKeepsOnlyWhatIsDeclaredAndInBounds(t *testing.T) {
	s, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	kept, dropped := s.Filter("level_complete", raw(map[string]string{
		"mode":    `"ranked"`,
		"seconds": `312`,
		"ratio":   `0.5`,
		"won":     `true`,
		"map":     `"arena"`,
		"unknown": `1`, // undeclared
	}))
	if len(kept) != 5 || dropped != 1 {
		t.Fatalf("kept %v dropped %d", kept, dropped)
	}
	if kept["mode"].Enum != "ranked" || kept["seconds"].Num != 312 || kept["won"].Enum != "true" {
		t.Errorf("values wrong: %+v", kept)
	}

	bad := map[string]string{
		"mode":    `"cheater"`,      // not in the enum
		"seconds": `86401`,          // over max
		"ratio":   `"0.5"`,          // a string where a number is declared
		"won":     `1`,              // not a bool
		"map":     `"far too long"`, // over the cap
	}
	kept, dropped = s.Filter("level_complete", raw(bad))
	if len(kept) != 0 || dropped != len(bad) {
		t.Errorf("hostile values survived: kept %v dropped %d", kept, dropped)
	}
	for name, v := range map[string]string{
		"fraction for int": `1.5`, "nested object": `{"a":1}`, "array": `[1]`, "null": `null`,
		"huge exponent": `1e400`, "control in string": `"a\u0000b"`, "empty": ``,
	} {
		k, _ := s.Filter("level_complete", raw(map[string]string{"seconds": v, "map": v}))
		if len(k) != 0 {
			t.Errorf("%s: %q was kept as %v", name, v, k)
		}
	}
}

func TestFilterUnknownEventKeepsNothing(t *testing.T) {
	s, _ := Parse([]byte(good))
	if kept, dropped := s.Filter("nope", raw(map[string]string{"a": `1`})); len(kept) != 0 || dropped != 1 {
		t.Errorf("kept %v dropped %d", kept, dropped)
	}
}
