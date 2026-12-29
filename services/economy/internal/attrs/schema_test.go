package attrs

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// The declaration: every rule Declare enforces, each with the field named in the message, and the
// closed set it produces.

func i(v int64) *int64 { return &v }

func TestDeclareAcceptsTheDocumentedShape(t *testing.T) {
	s, problems := Declare(map[string]Spec{
		"level":          {Type: "integer", Min: i(0), Max: i(50), Description: "how far it has been raised"},
		"durability":     {Type: "integer", Min: i(0), Max: i(100)},
		"xp":             {Type: "integer"},
		"cooldown_until": {Type: "timestamp"},
	})
	if len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	if got := strings.Join(s.Names(), ","); got != "cooldown_until,durability,level,xp" {
		t.Errorf("names = %s", got)
	}
	xp, _ := s.Field("xp")
	if xp.Lo() != -MaxValue || xp.Hi() != MaxValue {
		t.Errorf("an integer with no bounds is held to the sanity bound, got %d..%d", xp.Lo(), xp.Hi())
	}
	if _, ok := s.Field("counter"); ok {
		t.Error("a declared set is closed: counter was never declared")
	}
}

func TestDeclareNilIsTheDefaultAndEmptyIsNoAttributes(t *testing.T) {
	s, problems := Declare(nil)
	if len(problems) != 0 || strings.Join(s.Names(), ",") != "available_at,counter,level" {
		t.Fatalf("absent declaration gave %v (%v), want the three defaults", s.Names(), problems)
	}
	level, _ := s.Field("level")
	if level.Type != TypeInteger || level.Lo() != 0 || level.Hi() != MaxValue {
		t.Errorf("default level = %+v, want integer 0..%d", level, int64(MaxValue))
	}
	if f, _ := s.Field("available_at"); f.Type != TypeTimestamp {
		t.Errorf("default available_at = %+v, want timestamp", f)
	}

	none, problems := Declare(map[string]Spec{})
	if len(problems) != 0 || len(none.Names()) != 0 {
		t.Fatalf("empty declaration gave %v (%v), want none", none.Names(), problems)
	}
	if err := P("level", 1).Validate(none); !errors.Is(err, ErrUnknown) {
		t.Errorf("a write under an empty declaration = %v, want ErrUnknown", err)
	}
}

func TestDeclareRefusals(t *testing.T) {
	tooMany := map[string]Spec{}
	for n := 0; n < MaxFields+1; n++ {
		tooMany["f"+string(rune('a'+n))] = Spec{Type: "integer"}
	}
	exactly := map[string]Spec{}
	for n := 0; n < MaxFields; n++ {
		exactly["f"+string(rune('a'+n))] = Spec{Type: "integer"}
	}
	if _, problems := Declare(exactly); len(problems) != 0 {
		t.Errorf("%d fields were refused: %v", MaxFields, problems)
	}

	cases := []struct {
		name string
		decl map[string]Spec
		want string
	}{
		{"upper case name", map[string]Spec{"Level": {Type: "integer"}}, `name "Level"`},
		{"leading digit", map[string]Spec{"1st": {Type: "integer"}}, `name "1st"`},
		{"hyphen", map[string]Spec{"cool-down": {Type: "timestamp"}}, `name "cool-down"`},
		{"empty name", map[string]Spec{"": {Type: "integer"}}, `name ""`},
		{"name of 33", map[string]Spec{"a" + strings.Repeat("b", 32): {Type: "integer"}}, "name"},
		{"too many", tooMany, "at most 16"},
		{"no type", map[string]Spec{"xp": {}}, "item_attrs.xp: type is required"},
		{"unknown type", map[string]Spec{"xp": {Type: "text"}}, `item_attrs.xp: type "text"`},
		{"min on a timestamp", map[string]Spec{"t": {Type: "timestamp", Min: i(0)}}, "item_attrs.t: min and max apply to integer"},
		{"max on a timestamp", map[string]Spec{"t": {Type: "timestamp", Max: i(9)}}, "item_attrs.t: min and max apply to integer"},
		{"min above max", map[string]Spec{"xp": {Type: "integer", Min: i(5), Max: i(4)}}, "item_attrs.xp: min 5 is above max 4"},
		{"max out of range", map[string]Spec{"xp": {Type: "integer", Max: i(MaxValue + 1)}}, "item_attrs.xp: max 1000000001"},
		{"min out of range", map[string]Spec{"xp": {Type: "integer", Min: i(-MaxValue - 1)}}, "item_attrs.xp: min -1000000001"},
		{"long description", map[string]Spec{"xp": {Type: "integer", Description: strings.Repeat("x", MaxDescriptionLength+1)}}, "item_attrs.xp: description"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, problems := Declare(tc.decl)
			if s != nil || len(problems) == 0 {
				t.Fatalf("accepted: %v", s)
			}
			if !strings.Contains(strings.Join(problems, "; "), tc.want) {
				t.Errorf("problems %v do not contain %q", problems, tc.want)
			}
		})
	}

	// Every problem is reported at once, not just the first.
	_, problems := Declare(map[string]Spec{"a": {Type: "text"}, "b": {Type: "integer", Min: i(3), Max: i(1)}})
	if len(problems) != 2 {
		t.Errorf("got %d problems %v, want both", len(problems), problems)
	}
}

func declared(t *testing.T) *Schema {
	t.Helper()
	s, problems := Declare(map[string]Spec{
		"level":          {Type: "integer", Min: i(0), Max: i(5)},
		"durability":     {Type: "integer", Min: i(0), Max: i(100)},
		"xp":             {Type: "integer"},
		"cooldown_until": {Type: "timestamp"},
	})
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	return s
}

func TestPatchIsHeldToTheDeclaration(t *testing.T) {
	s := declared(t)
	ok := []string{`{"durability": 100}`, `{"xp": -7}`, `{"cooldown_until": "2026-11-05T09:30:00Z"}`, `{"cooldown_until": null}`, `{"level": 5, "xp": 1}`}
	for _, raw := range ok {
		if err := mustPatch(t, raw).Validate(s); err != nil {
			t.Errorf("%s refused: %v", raw, err)
		}
	}
	unknown := []string{`{"counter": 1}`, `{"level": 1, "available_at": null}`}
	for _, raw := range unknown {
		err := mustPatch(t, raw).Validate(s)
		if !errors.Is(err, ErrUnknown) || !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v, want ErrUnknown (which is also ErrInvalid)", raw, err)
		}
	}
	invalid := []string{
		`{"level": 6}`, `{"durability": -1}`, `{"durability": 1.5}`, `{"durability": "7"}`, `{"durability": null}`,
		`{"cooldown_until": 5}`, `{"cooldown_until": "tomorrow"}`, `{"cooldown_until": "0001-01-01T00:00:00Z"}`, `{}`,
	}
	for _, raw := range invalid {
		err := mustPatch(t, raw).Validate(s)
		if !errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnknown) {
			t.Errorf("%s = %v, want ErrInvalid and not ErrUnknown", raw, err)
		}
	}
}

func TestAdvanceWorksOnAnyDeclaredIntegerAndIsCappedByItsMax(t *testing.T) {
	s := declared(t)

	next, value, err := Advance{Field: "durability", By: 5}.Apply(s, Attrs(P("durability", 90)))
	if err != nil || value != 95 || next.Int("durability") != 95 {
		t.Fatalf("90 + 5 = %d (%v), want 95", value, err)
	}
	// The field's own max applies even when the caller sets none, or a looser one.
	for _, adv := range []Advance{{Field: "durability", By: 11}, {Field: "durability", By: 11, Max: 500}} {
		got, _, err := adv.Apply(s, Attrs(P("durability", 90)))
		if !errors.Is(err, ErrAboveMax) || got.Int("durability") != 90 {
			t.Errorf("%+v: err %v, durability %d, want ErrAboveMax and the unchanged 90", adv, err, got.Int("durability"))
		}
	}
	// The caller's ceiling still applies when it is the tighter one.
	if _, _, err := (Advance{Field: "level", By: 1, Max: 3}).Apply(s, Attrs(P("level", 3))); !errors.Is(err, ErrAboveMax) {
		t.Errorf("level 3 + 1 with ceiling 3 = %v, want ErrAboveMax", err)
	}
	// An unset field advances from zero.
	if _, v, err := (Advance{Field: "xp", By: 40}).Apply(s, Attrs{}); err != nil || v != 40 {
		t.Errorf("xp from nothing = %d (%v), want 40", v, err)
	}

	if err := (Advance{Field: "counter", By: 1}).Validate(s); !errors.Is(err, ErrUnknown) {
		t.Errorf("advance of an undeclared field = %v, want ErrUnknown", err)
	}
	err = (Advance{Field: "cooldown_until", By: 1}).Validate(s)
	if !errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnknown) {
		t.Errorf("advance of a timestamp = %v, want ErrInvalid and not ErrUnknown", err)
	}
}

func TestAReadKeepsAFieldTheDeclarationNoLongerNames(t *testing.T) {
	s := declared(t)
	held, err := Decode([]byte(`{"level": 2, "counter": 9}`))
	if err != nil {
		t.Fatal(err)
	}
	shown := s.Present(held)
	if shown.Int("counter") != 9 {
		t.Errorf("a read dropped counter: %v", shown)
	}
	// A declared set reports what is held and no more: no zero is invented.
	if _, ok := shown["durability"]; ok {
		t.Errorf("a read invented durability: %v", shown)
	}
	if err := P("counter", 1).Validate(s); !errors.Is(err, ErrUnknown) {
		t.Errorf("writing the removed field = %v, want ErrUnknown", err)
	}
	// A write to a declared field carries the removed one along untouched.
	after := P("level", 3).Apply(s, held)
	if after.Int("counter") != 9 || after.Int("level") != 3 {
		t.Errorf("patch gave %v, want level 3 and counter 9 kept", after)
	}
}

func TestPresentOfTheDefaultSetKeepsTheOldShape(t *testing.T) {
	out, _ := json.Marshal(Default().Present(nil))
	if string(out) != `{"counter":0,"level":0}` {
		t.Errorf("untouched possession under the default set = %s", out)
	}
	at := time.Date(2026, 11, 5, 9, 30, 0, 0, time.UTC)
	out, _ = json.Marshal(Default().Present(Attrs(P("available_at", at))))
	if string(out) != `{"available_at":"2026-11-05T09:30:00Z","counter":0,"level":0}` {
		t.Errorf("= %s", out)
	}
	var nilAttrs Attrs
	if out, _ := json.Marshal(nilAttrs); string(out) != "{}" {
		t.Errorf("nil attrs marshal as %s, want {}", out)
	}
}
