package instances_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/instances"
)

// fixturePath is the example economy.rules document: nine instanced items on realistic numbers.
const fixturePath = "../../testdata/economy.rules.json"

// fixture is the parts of the example document these tests need.
type fixture struct {
	Items []struct {
		ID        string `json:"id"`
		Stackable bool   `json:"stackable"`
		MaxStack  int64  `json:"max_stack"`
	} `json:"items"`
	ItemAttrs map[string]attrs.Spec `json:"item_attrs"`
	Instances json.RawMessage       `json:"instances"`
}

func readFixture(t testing.TB) fixture {
	t.Helper()
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read the fixture: %v", err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("decode the fixture: %v", err)
	}
	return f
}

func (f fixture) schema(t testing.TB) *attrs.Schema {
	t.Helper()
	schema, problems := attrs.Declare(f.ItemAttrs)
	if len(problems) > 0 {
		t.Fatalf("the fixture's item_attrs do not declare: %v", problems)
	}
	return schema
}

func (f fixture) catalogue() func(string) (bool, bool) {
	return func(id string) (bool, bool) {
		for _, it := range f.Items {
			if it.ID == id {
				return it.Stackable, true
			}
		}
		return false, false
	}
}

func loadRules(t testing.TB) *instances.Rules {
	t.Helper()
	f := readFixture(t)
	r, problems := instances.Parse(f.Instances, f.schema(t), f.catalogue())
	if len(problems) > 0 {
		t.Fatalf("the fixture does not parse: %v", problems)
	}
	return r
}

// script is a Draw that answers a recorded sequence and records what it was asked.
type script struct {
	t      testing.TB
	values []int64
	asked  []int64
}

func (s *script) draw(n int64) int64 {
	i := len(s.asked)
	s.asked = append(s.asked, n)
	if i >= len(s.values) {
		s.t.Fatalf("draw %d (of %d) was not scripted", i+1, n)
	}
	return s.values[i]
}

func (s *script) done(want ...int64) {
	s.t.Helper()
	if !reflect.DeepEqual(s.asked, want) {
		s.t.Errorf("draws asked for = %v, want %v", s.asked, want)
	}
}

// at builds a copy's attrs: level, primary kind and value, then kind and value per slot.
func at(numbers ...int64) attrs.Attrs {
	names := []string{"level", "main_kind", "main_val", "s1_kind", "s1_val", "s2_kind", "s2_val", "s3_kind", "s3_val", "s4_kind", "s4_val"}
	out := attrs.Attrs{}
	for i, name := range names {
		var v int64
		if i < len(numbers) {
			v = numbers[i]
		}
		raw, _ := json.Marshal(v)
		out[name] = raw
	}
	return out
}

func ints(a attrs.Attrs) []int64 {
	names := []string{"level", "main_kind", "main_val", "s1_kind", "s1_val", "s2_kind", "s2_val", "s3_kind", "s3_val", "s4_kind", "s4_val"}
	out := make([]int64, len(names))
	for i, name := range names {
		out[i] = a.Int(name)
	}
	return out
}

func pot(pairs ...any) []instances.Material {
	var out []instances.Material
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, instances.Material{Item: "resource." + pairs[i].(string) + "_essence", Amount: int64(pairs[i+1].(int))})
	}
	return out
}

func TestFixtureParsesAndDeclaresNineItems(t *testing.T) {
	r := loadRules(t)
	if got := len(r.Items()); got != 9 {
		t.Fatalf("instanced items = %d, want 9: %v", got, r.Items())
	}
	if r.MaxPerItem() != 8 || r.MaxLevel() != 12 {
		t.Errorf("max_per_item = %d, max_level = %d; want 8 and 12", r.MaxPerItem(), r.MaxLevel())
	}
	if !r.Instanced("spell.fireball") || r.Instanced("resource.fire_essence") || r.Instanced("nope") {
		t.Error("Instanced does not follow instances.items")
	}
	// The document a player reads is the document the rules were built from.
	again, problems := instances.Parse(r.Document(), readFixture(t).schema(t), readFixture(t).catalogue())
	if len(problems) > 0 {
		t.Fatalf("the disclosed document does not parse back: %v", problems)
	}
	if string(again.Document()) != string(r.Document()) {
		t.Error("the disclosed document is not stable across a round trip")
	}
}

func TestAbsentBlockIsNoInstancedItems(t *testing.T) {
	f := readFixture(t)
	for _, raw := range []string{"", "null", "  "} {
		r, problems := instances.Parse(json.RawMessage(raw), f.schema(t), f.catalogue())
		if r != nil || len(problems) > 0 {
			t.Errorf("Parse(%q) = %v, %v; want nil rules and no problem", raw, r, problems)
		}
	}
	var none *instances.Rules
	if none.Instanced("spell.fireball") || none.MaxPerItem() != 0 || string(none.Document()) != "null" || none.Items() != nil {
		t.Error("nil rules are not an empty rule set")
	}
	if _, err := none.Grant("spell.fireball", nil); !errors.Is(err, instances.ErrNotInstanced) {
		t.Errorf("Grant on nil rules = %v, want ErrNotInstanced", err)
	}
	if _, _, err := none.Upgrade("spell.fireball", nil, nil, nil); !errors.Is(err, instances.ErrNotInstanced) {
		t.Errorf("Upgrade on nil rules = %v, want ErrNotInstanced", err)
	}
}

// TestOddsTable is the table of design/33 §4: one copy with two "power" secondaries, one "flow"
// and one "growth", and three pots of four materials. The numbers are the design's, not this
// code's.
func TestOddsTable(t *testing.T) {
	r := loadRules(t)
	// Level 2, because one level from 2 costs 2 + 2 = 4. Slots: kind 31 and 20 (power), 5 (flow), 21 (growth).
	copyAttrs := at(2, 1, 40, 31, 30, 20, 8, 5, 12, 21, 20)
	for _, tc := range []struct {
		name string
		pot  []instances.Material
		want [4]int64
	}{
		{"4 fire", pot("fire", 4), [4]int64{1600, 1600, 400, 400}},
		{"2 fire + 2 water", pot("fire", 2, "water", 2), [4]int64{1000, 1000, 1000, 400}},
		{"4 nature", pot("nature", 4), [4]int64{400, 400, 400, 1600}},
	} {
		got := r.Odds("spell.fireball", copyAttrs, tc.pot)
		if len(got) != 4 {
			t.Fatalf("%s: %d candidates, want 4: %+v", tc.name, len(got), got)
		}
		for i, w := range got {
			if w.Slot != i+1 || w.Weight != tc.want[i] {
				t.Errorf("%s: slot %d = %+v, want weight %d", tc.name, i+1, w, tc.want[i])
			}
		}
	}
}

// TestIncrementExample: kind 31 has step 15; at tier 90 on an item whose power scale is 700 the
// rise is 15 × 0.9 × 0.7 = 9.45, so 9. The primary (kind 1, step 8) rises by 5.6, so 6.
func TestIncrementExample(t *testing.T) {
	r := loadRules(t)
	s := &script{t: t, values: []int64{0, 2}} // slot 1, then tiers[2] = 90
	next, steps, err := r.Upgrade("spell.fireball", at(2, 1, 40, 31, 30, 20, 8, 5, 12, 21, 20), pot("fire", 4), s.draw)
	if err != nil {
		t.Fatal(err)
	}
	s.done(4000, 4)
	if len(steps) != 1 {
		t.Fatalf("steps = %d, want 1", len(steps))
	}
	step := steps[0]
	if step.Level != 3 || step.Primary != (instances.PrimaryGain{Kind: 1, Add: 6, Value: 46}) {
		t.Errorf("step = level %d primary %+v", step.Level, step.Primary)
	}
	want := instances.Rolled{Slot: 1, Kind: 31, Tier: 90, Add: 9, Value: 39}
	if step.Rolled == nil || *step.Rolled != want {
		t.Errorf("rolled = %+v, want %+v", step.Rolled, want)
	}
	if got, want := ints(next), []int64{3, 1, 46, 31, 39, 20, 8, 5, 12, 21, 20}; !reflect.DeepEqual(got, want) {
		t.Errorf("attrs = %v, want %v", got, want)
	}
}

// TestGrantDrawOrder pins the order and the range of every draw of a grant, worked by hand from
// the fixture's fireball: primary kind, primary start, secondary count, then kind and start per
// slot with the kinds already on the copy left out.
func TestGrantDrawOrder(t *testing.T) {
	r := loadRules(t)
	s := &script{t: t, values: []int64{0, 10, 80, 0, 5, 35, 20, 89, 0}}
	got, err := r.Grant("spell.fireball", s.draw)
	if err != nil {
		t.Fatal(err)
	}
	// 100: primary weights 70 + 30, 0 lands on kind 1. 31: its band 30..60, 30 + 10 = 40, × 0.7 = 28.
	// 100: count weights 70 + 30, 80 lands on 3 slots.
	// 106: the eleven weighted kinds (6 + 10 × 10), 0 lands on kind 20. 6: band 5..10, 5 + 5 = 10,
	// and kind 20's group is one the fireball does not scale.
	// 100: without kind 20, 35 lands on kind 8. 21: band 20..40, 40 × 0.6 = 24.
	// 90: without 20 and 8, 89 lands on the last, kind 52. 31: band 30..60, 30 × 0.7 = 21.
	s.done(100, 31, 100, 106, 6, 100, 21, 90, 31)
	if want := []int64{0, 1, 28, 20, 10, 8, 24, 52, 21, 0, 0}; !reflect.DeepEqual(ints(got), want) {
		t.Errorf("attrs = %v, want %v", ints(got), want)
	}
	if len(got) != 11 {
		t.Errorf("a grant sets %d attributes, want all 11 (empty slots as 0)", len(got))
	}
}

// TestUpgradeUnlockThenRaise is the answer design/33 §5 shows, worked by hand: a level-3 copy, a
// pot of 9 + 2 = 11 (the cost of levels 4 and 5), an unlock at level 4 and a raise at level 5.
func TestUpgradeUnlockThenRaise(t *testing.T) {
	r := loadRules(t)
	cur := at(3, 1, 54, 31, 30, 20, 8)
	p := pot("fire", 9, "water", 2)
	s := &script{t: t, values: []int64{28000, 5, 100, 2}}
	next, steps, err := r.Upgrade("spell.fireball", cur, p, s.draw)
	if err != nil {
		t.Fatal(err)
	}
	// power = 100 × 11 + 3 × 9 × 100 = 3800, flow = 1100 + 3 × 2 × 100 = 1700, growth = 1100.
	// Unlock: each unused kind's weight × its table weight 10: 21 (growth) 11000; 22, 5, 8 (flow)
	// 17000 each; 30, 40, 41, 51, 52 (power) 38000 each: 252000. 28000 passes 21 and 22 and lands
	// on kind 5; its band 10..20, 10 + 5 = 15, × 0.6 = 9.
	// Raise: slots 1 and 2 (power) 3800 each, slot 3 (flow) 1700: 9300. 100 lands on slot 1.
	s.done(252000, 11, 9300, 4)
	if len(steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(steps))
	}
	if steps[0].Level != 4 || steps[0].Primary != (instances.PrimaryGain{Kind: 1, Add: 6, Value: 60}) {
		t.Errorf("step 1 = level %d primary %+v", steps[0].Level, steps[0].Primary)
	}
	wantUnlock := []instances.SlotWeight{
		{Kind: 21, Weight: 11000}, {Kind: 22, Weight: 17000}, {Kind: 5, Weight: 17000}, {Kind: 8, Weight: 17000},
		{Kind: 30, Weight: 38000}, {Kind: 40, Weight: 38000}, {Kind: 41, Weight: 38000},
		{Kind: 51, Weight: 38000}, {Kind: 52, Weight: 38000},
	}
	if !reflect.DeepEqual(steps[0].Odds, wantUnlock) {
		t.Errorf("unlock odds = %+v\nwant %+v", steps[0].Odds, wantUnlock)
	}
	if want := (instances.Rolled{Slot: 3, Unlock: true, Kind: 5, Add: 9, Value: 9}); steps[0].Rolled == nil || *steps[0].Rolled != want {
		t.Errorf("unlock rolled = %+v, want %+v", steps[0].Rolled, want)
	}
	if steps[1].Level != 5 || steps[1].Primary != (instances.PrimaryGain{Kind: 1, Add: 6, Value: 66}) {
		t.Errorf("step 2 = level %d primary %+v", steps[1].Level, steps[1].Primary)
	}
	wantRaise := []instances.SlotWeight{{Slot: 1, Kind: 31, Weight: 3800}, {Slot: 2, Kind: 20, Weight: 3800}, {Slot: 3, Kind: 5, Weight: 1700}}
	if !reflect.DeepEqual(steps[1].Odds, wantRaise) {
		t.Errorf("raise odds = %+v, want %+v", steps[1].Odds, wantRaise)
	}
	if want := (instances.Rolled{Slot: 1, Kind: 31, Tier: 90, Add: 9, Value: 39}); steps[1].Rolled == nil || *steps[1].Rolled != want {
		t.Errorf("raise rolled = %+v, want %+v", steps[1].Rolled, want)
	}
	if want := []int64{5, 1, 66, 31, 39, 20, 8, 5, 9, 0, 0}; !reflect.DeepEqual(ints(next), want) {
		t.Errorf("attrs = %v, want %v", ints(next), want)
	}
	// The weights disclosed before the upgrade are the weights its first level used.
	if got := r.Odds("spell.fireball", cur, p); !reflect.DeepEqual(got, steps[0].Odds) {
		t.Errorf("Odds = %+v, but the first step rolled with %+v", got, steps[0].Odds)
	}
	// The copy handed in is not changed.
	if !reflect.DeepEqual(ints(cur), []int64{3, 1, 54, 31, 30, 20, 8, 0, 0, 0, 0}) {
		t.Errorf("Upgrade changed its input: %v", ints(cur))
	}
}

// TestCapsLeaveTheDraw: a secondary at its cap is not a candidate, a rise is clamped to the cap,
// and when nothing can rise the level still counts and nothing is drawn.
func TestCapsLeaveTheDraw(t *testing.T) {
	r := loadRules(t)
	// Fireball caps: kind 31 is 150 × 0.7 = 105, kind 5 is 100 × 0.6 = 60, and kind 20, whose group
	// no item scales, is its own 50.
	cur := at(0, 1, 40, 31, 105, 20, 49)
	odds := r.Odds("spell.fireball", cur, pot("fire", 2))
	if len(odds) != 1 || odds[0].Slot != 2 || odds[0].Kind != 20 {
		t.Fatalf("odds = %+v, want only slot 2", odds)
	}
	s := &script{t: t, values: []int64{0, 3}}
	next, steps, err := r.Upgrade("spell.fireball", cur, pot("fire", 2), s.draw)
	if err != nil {
		t.Fatal(err)
	}
	// Kind 20 at tier 100 would gain its step of 5; only 1 is left under the cap of 50.
	if got := steps[0].Rolled; got == nil || got.Add != 1 || got.Value != 50 {
		t.Errorf("rolled = %+v, want add 1 to the cap 50", got)
	}
	s = &script{t: t}
	next, steps, err = r.Upgrade("spell.fireball", next, pot("fire", 3), s.draw)
	if err != nil {
		t.Fatal(err)
	}
	s.done()
	if steps[0].Rolled != nil || len(steps[0].Odds) != 0 || steps[0].Odds == nil {
		t.Errorf("with every secondary capped the step is %+v; want no roll and an empty odds list", steps[0])
	}
	if next.Int("level") != 2 {
		t.Errorf("level = %d, want 2: the level counts even when nothing could rise", next.Int("level"))
	}

	// The primary stops at its cap too: kind 1 on a fireball is 160 × 0.7 = 112.
	_, steps, err = r.Upgrade("spell.fireball", at(0, 1, 110, 31, 105), pot("fire", 5), (&script{t: t}).draw)
	if err != nil {
		t.Fatal(err)
	}
	if steps[0].Primary.Add != 2 || steps[0].Primary.Value != 112 || steps[1].Primary.Add != 0 || steps[1].Primary.Value != 112 {
		t.Errorf("primary gains = %+v then %+v, want 2 to the cap and then 0", steps[0].Primary, steps[1].Primary)
	}
}

// TestUnlockLevels: a copy with two secondaries unlocks at 4 and 8; at 12 its slots are full and
// the level raises instead.
func TestUnlockLevels(t *testing.T) {
	r := loadRules(t)
	cur := at(0, 1, 30, 31, 30, 20, 8)
	// 90 materials is the whole climb from 0 to 12. Every draw answers 0.
	zero := func(int64) int64 { return 0 }
	next, steps, err := r.Upgrade("spell.fireball", cur, pot("nature", 90), zero)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 12 || next.Int("level") != 12 {
		t.Fatalf("steps = %d, level = %d; want 12 and 12", len(steps), next.Int("level"))
	}
	for _, step := range steps {
		unlocked := step.Rolled != nil && step.Rolled.Unlock
		if want := step.Level == 4 || step.Level == 8; unlocked != want {
			t.Errorf("level %d: unlock = %v, want %v", step.Level, unlocked, want)
		}
	}
	if next.Int("s3_kind") == 0 || next.Int("s4_kind") == 0 {
		t.Errorf("slots after the climb = %v, want all four filled", ints(next))
	}
	seen := map[int64]bool{next.Int("main_kind"): true}
	for _, name := range []string{"s1_kind", "s2_kind", "s3_kind", "s4_kind"} {
		if seen[next.Int(name)] {
			t.Errorf("kind %d is on the copy twice: %v", next.Int(name), ints(next))
		}
		seen[next.Int(name)] = true
	}
}

func TestUpgradeRefusals(t *testing.T) {
	r := loadRules(t)
	fresh := at(3, 1, 54, 31, 30, 20, 8)
	never := func(int64) int64 { t.Fatal("a refused upgrade drew"); return 0 }

	if got, want := r.ValidTotals(3), []int64{5, 11, 18, 26, 35, 45, 56, 68, 81}; !reflect.DeepEqual(got, want) {
		t.Errorf("ValidTotals(3) = %v, want %v", got, want)
	}
	if got := r.ValidTotals(0); got[len(got)-1] != 90 || len(got) != 12 {
		t.Errorf("ValidTotals(0) = %v, want twelve totals ending at 90", got)
	}
	if got := r.ValidTotals(12); len(got) != 0 {
		t.Errorf("ValidTotals(12) = %v, want none", got)
	}

	_, _, err := r.Upgrade("spell.fireball", fresh, pot("fire", 6), never)
	var inexact *instances.PotError
	if !errors.As(err, &inexact) || !errors.Is(err, instances.ErrPotNotExact) {
		t.Fatalf("a pot of 6 at level 3 = %v, want a PotError", err)
	}
	if inexact.Total != 6 || !reflect.DeepEqual(inexact.ValidTotals[:3], []int64{5, 11, 18}) {
		t.Errorf("PotError = %+v, want total 6 and totals starting 5, 11, 18", inexact)
	}

	for name, tc := range map[string]struct {
		item string
		cur  attrs.Attrs
		pot  []instances.Material
		want error
	}{
		"not instanced":    {"resource.fire_essence", fresh, pot("fire", 5), instances.ErrNotInstanced},
		"unknown material": {"spell.fireball", fresh, []instances.Material{{Item: "spell.fireball", Amount: 5}}, instances.ErrMaterialUnknown},
		"empty pot":        {"spell.fireball", fresh, nil, instances.ErrPotNotExact},
		"empty pot at max": {"spell.fireball", at(12, 1, 54), nil, instances.ErrMaxLevel},
		"negative amount":  {"spell.fireball", fresh, pot("fire", -5), instances.ErrInvalidPot},
		// A negative amount is judged before what it is an amount of.
		"negative, unknown": {"spell.fireball", fresh, []instances.Material{{Item: "spell.fireball", Amount: -1}, {Item: "nope", Amount: 5}}, instances.ErrInvalidPot},
		// A leg of zero is not in the pot, so this pot is empty: its total is 0.
		"zero amount":               {"spell.fireball", fresh, pot("fire", 0), instances.ErrPotNotExact},
		"zero of something unknown": {"spell.fireball", fresh, []instances.Material{{Item: "nope", Amount: 0}}, instances.ErrPotNotExact},
		// Legs of one material are added together: 2 + 4 is 6, which is not exact at level 3. A
		// negative leg is never netted against another: 6 and -1 is malformed, not a pot of 5.
		"material twice, inexact": {"spell.fireball", fresh, pot("fire", 2, "fire", 4), instances.ErrPotNotExact},
		"material twice, netted":  {"spell.fireball", fresh, pot("fire", 6, "fire", -1), instances.ErrInvalidPot},
		"an absurd amount":        {"spell.fireball", fresh, pot("fire", 2_000_000_000), instances.ErrInvalidPot},
		"too many legs":           {"spell.fireball", fresh, make([]instances.Material, 17), instances.ErrInvalidPot},
		"at max level":            {"spell.fireball", at(12, 1, 54), pot("fire", 2), instances.ErrMaxLevel},
		"pot past max level":      {"spell.fireball", at(11, 1, 54), pot("fire", 14), instances.ErrMaxLevel},
	} {
		if _, _, err := r.Upgrade(tc.item, tc.cur, tc.pot, never); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		if got := r.Odds(tc.item, tc.cur, tc.pot); got != nil {
			t.Errorf("%s: Odds = %+v, want nil for an upgrade that would be refused", name, got)
		}
	}
	// Legs of one material are one quantity: 2 + 3 fire is the 5 that level 3 costs, and the pot
	// the rules read back is one leg. A leg of zero, even of something unknown, is not in it.
	split := []instances.Material{{Item: "resource.fire_essence", Amount: 2}, {Item: "nope", Amount: 0}, {Item: "resource.fire_essence", Amount: 3}}
	if legs, err := r.Pot(split); err != nil || !reflect.DeepEqual(legs, pot("fire", 5)) {
		t.Errorf("Pot(2 fire, 0 nope, 3 fire) = %+v, %v; want one leg of 5 fire", legs, err)
	}
	if _, steps, err := r.Upgrade("spell.fireball", fresh, split, func(int64) int64 { return 0 }); err != nil || len(steps) != 1 {
		t.Errorf("a pot split over two legs = %d steps, %v; want one level", len(steps), err)
	}
	if !reflect.DeepEqual(r.Odds("spell.fireball", fresh, split), r.Odds("spell.fireball", fresh, pot("fire", 5))) {
		t.Error("a split pot does not have the odds of the same pot in one leg")
	}
	// The pot comes back in item-id order whatever order it was sent in.
	if legs, _ := r.Pot(pot("water", 2, "fire", 9)); !reflect.DeepEqual(legs, pot("fire", 9, "water", 2)) {
		t.Errorf("Pot = %+v, want fire before water", legs)
	}

	// One level short of the top is exact, and is the last one.
	if _, steps, err := r.Upgrade("spell.fireball", at(11, 1, 54), pot("fire", 13), func(int64) int64 { return 0 }); err != nil || len(steps) != 1 {
		t.Errorf("11 to 12 = %d steps, %v", len(steps), err)
	}
}

func TestBrokenDrawRollsNothing(t *testing.T) {
	r := loadRules(t)
	for name, draw := range map[string]instances.Draw{
		"negative": func(int64) int64 { return -1 },
		"past n":   func(n int64) int64 { return n },
		"nil":      nil,
	} {
		if got, err := r.Grant("spell.fireball", draw); !errors.Is(err, instances.ErrDraw) || got != nil {
			t.Errorf("%s: Grant = %v, %v; want ErrDraw and nothing", name, got, err)
		}
		if got, _, err := r.Upgrade("spell.fireball", at(0, 1, 30, 31, 30), pot("fire", 2), draw); !errors.Is(err, instances.ErrDraw) || got != nil {
			t.Errorf("%s: Upgrade = %v, %v; want ErrDraw and nothing", name, got, err)
		}
	}
}

// TestEveryGrantFitsItsCapsAndTheSchema rolls every item many times from a small generator and
// checks what comes out is a copy the declared attributes can store.
func TestEveryGrantFitsItsCapsAndTheSchema(t *testing.T) {
	r := loadRules(t)
	f := readFixture(t)
	schema := f.schema(t)
	state := uint64(0x9e3779b97f4a7c15)
	draw := func(n int64) int64 {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		return int64(state % uint64(n))
	}
	for _, item := range r.Items() {
		for i := 0; i < 300; i++ {
			got, err := r.Grant(item, draw)
			if err != nil {
				t.Fatalf("%s: %v", item, err)
			}
			if err := attrs.Patch(got).Validate(schema); err != nil {
				t.Fatalf("%s: a rolled copy does not fit item_attrs: %v (%v)", item, err, ints(got))
			}
			n := ints(got)
			if n[0] != 0 || n[1] == 0 || n[3] == 0 || n[5] == 0 || n[9] != 0 {
				t.Fatalf("%s: a fresh copy is level 0 with a primary and two or three secondaries, got %v", item, n)
			}
			// And the whole climb keeps fitting.
			next, _, err := r.Upgrade(item, got, pot("fire", 30, "water", 30, "nature", 30), draw)
			if err != nil {
				t.Fatalf("%s: climb: %v", item, err)
			}
			if err := attrs.Patch(next).Validate(schema); err != nil {
				t.Fatalf("%s: a maxed copy does not fit item_attrs: %v (%v)", item, err, ints(next))
			}
		}
	}
}

// rosterItemPattern and the two limits are the Allocator's rules for one entry of a signed
// roster's item list (services/allocator/internal/api/roster.go). They are restated because that
// package is another module's internal one; a descriptor that breaks either is refused there and
// takes the whole roster with it.
var rosterItemPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)

const rosterMaxItemLength = 128

func TestDescriptorFitsARosterEntry(t *testing.T) {
	r := loadRules(t)
	got := r.Descriptor("spell.flame_sigil", "k3f9a2c17d0q", at(3, 1, 54, 31, 30, 20, 8))
	if want := "spell.flame_sigil:k3f9a2c17d0q:3.1.54.31.30.20.8.0.0.0.0"; got != want {
		t.Errorf("descriptor = %q, want %q", got, want)
	}
	// And back, from the right.
	item, ref, back, ok := r.ParseDescriptor(got)
	if !ok || item != "spell.flame_sigil" || ref != "k3f9a2c17d0q" || !reflect.DeepEqual(ints(back), []int64{3, 1, 54, 31, 30, 20, 8, 0, 0, 0, 0}) {
		t.Errorf("ParseDescriptor(%q) = %q %q %v %v", got, item, ref, ints(back), ok)
	}
	var none *instances.Rules
	if _, _, _, ok := none.ParseDescriptor(got); ok {
		t.Error("rules that declare no fields parsed a descriptor")
	}
	// The worst case of every item: the longest ref the service mints and every attribute at its
	// declared maximum.
	for _, item := range r.Items() {
		d := r.Descriptor(item, strings.Repeat("z", instances.UniqueRefLength), at(12, 255, 10000, 255, 10000, 255, 10000, 255, 10000, 255, 10000))
		if !rosterItemPattern.MatchString(d) || len(d) > rosterMaxItemLength {
			t.Errorf("%s: descriptor %q (%d characters) is not a roster entry", item, d, len(d))
		}
	}
}

// TestLoadRefusals: every rule Parse enforces, each reported with the field it is about.
func TestLoadRefusals(t *testing.T) {
	f := readFixture(t)
	for name, tc := range map[string]struct {
		edit func(doc map[string]any)
		want string
	}{
		"an instanced item that is stackable": {
			func(doc map[string]any) { move(doc, "items", "spell.fireball", "resource.fire_essence") },
			"instances.items.resource.fire_essence: is stackable"},
		"an instanced item the catalogue lacks": {
			func(doc map[string]any) { move(doc, "items", "spell.fireball", "spell.missing") },
			"instances.items.spell.missing: is not an item the catalogue declares"},
		"a field that is not a declared attribute": {
			func(doc map[string]any) { dig(doc, "fields")["level"] = "tier" },
			`instances.fields.level: "tier" is not an attribute item_attrs declares`},
		"a secondary field that is not declared": {
			func(doc map[string]any) { dig(doc, "fields", "secondary", 2)["value"] = "s9_val" },
			`instances.fields.secondary[2].value: "s9_val" is not an attribute item_attrs declares`},
		"a field used twice": {
			func(doc map[string]any) { dig(doc, "fields", "secondary", 1)["kind"] = "s1_kind" },
			`instances.fields.secondary[1].kind: "s1_kind" is already used by fields.secondary[0].kind`},
		"an undeclared kind in an item": {
			func(doc map[string]any) { dig(doc, "items", "spell.fireball", "secondary", 0)["kind"] = 99 },
			"instances.items.spell.fireball.secondary[0]: kind 99 is not declared under instances.kinds"},
		"an undeclared kind in a material": {
			func(doc map[string]any) {
				dig(doc, "materials", "resource.fire_essence")["affinity"] = []any{map[string]any{"kind": 99, "weight": 10}}
			},
			"instances.materials.resource.fire_essence.affinity[0].kind: 99 is not a declared kind"},
		"a primary kind without primary_start": {
			func(doc map[string]any) { dig(doc, "items", "spell.fireball", "primary", 0)["kind"] = 20 },
			"instances.items.spell.fireball.primary[0]: kind 20 declares no primary_start"},
		"a secondary kind without start": {
			func(doc map[string]any) { dig(doc, "items", "spell.fireball", "secondary", 0)["kind"] = 2 },
			"instances.items.spell.fireball.secondary[0]: kind 2 declares no start"},
		"fewer weighted secondary kinds than slots plus one": {
			func(doc map[string]any) {
				list := dig(doc, "items", "spell.emberguard")["secondary"].([]any)
				list[0].(map[string]any)["weight"] = 0
				list[1].(map[string]any)["weight"] = 0
			},
			"instances.items.spell.emberguard.secondary: 4 kinds have a weight above 0; at least 5 are needed"},
		"a material that is not declared": {
			func(doc map[string]any) { move(doc, "materials", "resource.fire_essence", "resource.missing") },
			"instances.materials.resource.missing: is not an item the catalogue declares"},
		"a material that is not stackable": {
			func(doc map[string]any) { move(doc, "materials", "resource.fire_essence", "spell.fireball") },
			"instances.materials.spell.fireball: is not a stackable item"},
		"a max above the value attribute's max": {
			func(doc map[string]any) { dig(doc, "kinds", "51")["max"] = 10001 },
			"instances.kinds.51.max: 10001 is above the max 10000 of the value attributes"},
		"a scaled cap above the value attribute's max": {
			func(doc map[string]any) {
				dig(doc, "kinds", "9")["max"] = 9000
				dig(doc, "items", "spell.wave_surge", "scale")["power"] = 1300
			},
			"instances.items.spell.wave_surge.primary[1]: kind 9 scaled by 1300 per mille reaches 11700, above the max 10000"},
		"a kind id above the kind attribute's max": {
			func(doc map[string]any) { move(doc, "kinds", "54", "300") },
			"instances.kinds.300: 300 is above the max 255 of the kind attributes"},
		"a kind that is not a number": {
			func(doc map[string]any) { move(doc, "kinds", "54", "steam") },
			"instances.kinds.steam: a kind is named by a positive integer"},
		"a band the wrong way round": {
			func(doc map[string]any) { dig(doc, "kinds", "5")["start"] = []any{20, 10} },
			"instances.kinds.5.start: [20, 10] is not a band"},
		"a band that starts at 0": {
			func(doc map[string]any) { dig(doc, "kinds", "5")["start"] = []any{0, 10} },
			"instances.kinds.5.start: [0, 10] is not a band of 1 <= lowest <= highest"},
		"a band above the kind's max": {
			func(doc map[string]any) { dig(doc, "kinds", "5")["primary_start"] = []any{20, 101} },
			"instances.kinds.5.primary_start: highest 101 is above the kind's max 100"},
		"a start without a step": {
			func(doc map[string]any) { delete(dig(doc, "kinds", "6"), "step") },
			"instances.kinds.6.step: required beside start"},
		"max_level above the level attribute's max": {
			func(doc map[string]any) { dig(doc, "upgrade")["max_level"] = 13 },
			`instances.upgrade.max_level: 13 is above the max 12 of the "level" attribute`},
		"a zero base weight": {
			func(doc map[string]any) { dig(doc, "upgrade")["base_weight"] = 0 },
			"instances.upgrade.base_weight: 0 is not 1-10000"},
		"a zero cost": {
			func(doc map[string]any) { dig(doc, "upgrade", "cost")["base"] = 0 },
			"instances.upgrade.cost.base: 0 is not 1-1000"},
		"max_per_item of zero": {
			func(doc map[string]any) { doc["max_per_item"] = 0 },
			"instances.max_per_item: 0 is not 1-1000"},
		"no tiers": {
			func(doc map[string]any) { doc["tiers"] = []any{} },
			"instances.tiers: 0 tiers are declared"},
		"an affinity naming an unknown group": {
			func(doc map[string]any) {
				dig(doc, "materials", "resource.fire_essence")["affinity"] = []any{map[string]any{"group": "pwoer", "weight": 100}}
			},
			`instances.materials.resource.fire_essence.affinity[0].group: "pwoer" is not the group of any declared kind`},
		"a scale naming an unknown group": {
			func(doc map[string]any) { dig(doc, "items", "spell.fireball", "scale")["pwoer"] = 700 },
			"instances.items.spell.fireball.scale.pwoer: is not the group of any declared kind"},
		"a secondary count above the slots": {
			func(doc map[string]any) { dig(doc, "items", "spell.fireball", "secondary_count", 0)["count"] = 5 },
			"instances.items.spell.fireball.secondary_count[0].count: 5 is not 0-4"},
		"a dismantle grant that is not stackable": {
			func(doc map[string]any) {
				dig(doc, "items", "spell.fireball", "dismantle", 0)["item"] = "spell.emberguard"
			},
			`instances.items.spell.fireball.dismantle[0].item: "spell.emberguard" is not stackable`},
		"an unknown member": {
			func(doc map[string]any) { doc["max_per_itme"] = 8 },
			`instances: json: unknown field "max_per_itme"`},
	} {
		var doc map[string]any
		if err := json.Unmarshal(f.Instances, &doc); err != nil {
			t.Fatal(err)
		}
		tc.edit(doc)
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		r, problems := instances.Parse(raw, f.schema(t), f.catalogue())
		if r != nil {
			t.Errorf("%s: rules were returned beside problems", name)
		}
		found := false
		for _, p := range problems {
			if strings.Contains(p, tc.want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: problems = %q\nwant one containing %q", name, problems, tc.want)
		}
	}
}

// TestLoadRefusesAMemberWrittenTwice: two members with one name would silently be the second,
// which in a document of odds is a silent change of somebody's chances.
func TestLoadRefusesAMemberWrittenTwice(t *testing.T) {
	f := readFixture(t)
	for name, tc := range map[string]struct{ find, with, want string }{
		"a kind":                     {`"kinds":{`, `"kinds":{"5":{"group":"flow","start":[1,2],"step":1,"max":9},`, "instances.kinds.5: the member is written twice"},
		"a top-level member":         {`"tiers":`, `"max_per_item":3,"tiers":`, "instances.max_per_item: the member is written twice"},
		"a member of a list element": {`{"count":2,`, `{"count":2,"count":3,`, "the member is written twice"},
	} {
		raw := strings.Replace(string(compact(t, f.Instances)), tc.find, tc.with, 1)
		if raw == string(compact(t, f.Instances)) {
			t.Fatalf("%s: the edit did not apply", name)
		}
		r, problems := instances.Parse(json.RawMessage(raw), f.schema(t), f.catalogue())
		if r != nil || len(problems) != 1 || !strings.Contains(problems[0], tc.want) {
			t.Errorf("%s: problems = %q, want %q", name, problems, tc.want)
		}
	}
}

// TestLoadRefusesAMemberSpeltInAnotherCase: encoding/json would read "Unlock_Every" as
// unlock_every, and take it over an unlock_every written beside it. No other reader of the document
// does, so a name is accepted in its documented spelling only, at every depth.
func TestLoadRefusesAMemberSpeltInAnotherCase(t *testing.T) {
	f := readFixture(t)
	for name, tc := range map[string]struct{ find, with, want string }{
		"a top-level member":       {`"max_per_item":`, `"Max_Per_Item":`, `instances.Max_Per_Item: the member is spelt "max_per_item"`},
		"a second spelling beside": {`"unlock_every":4`, `"unlock_every":4,"Unlock_Every":2`, `instances.upgrade.Unlock_Every: the member is spelt "unlock_every"`},
		"inside a kind":            {`"primary_step":8`, `"PRIMARY_STEP":8`, `instances.kinds.1.PRIMARY_STEP: the member is spelt "primary_step"`},
		"inside a list element":    {`{"count":2,`, `{"Count":2,`, `.secondary_count[0].Count: the member is spelt "count"`},
		"inside an affinity":       {`{"group":"power","weight":100}`, `{"group":"power","Weight":100}`, `.affinity[0].Weight: the member is spelt "weight"`},
	} {
		raw := strings.Replace(string(compact(t, f.Instances)), tc.find, tc.with, 1)
		if raw == string(compact(t, f.Instances)) {
			t.Fatalf("%s: the edit did not apply", name)
		}
		r, problems := instances.Parse(json.RawMessage(raw), f.schema(t), f.catalogue())
		if r != nil || len(problems) != 1 || !strings.Contains(problems[0], tc.want) {
			t.Errorf("%s: problems = %q, want %q", name, problems, tc.want)
		}
	}
	// Item ids, kind ids and group names are keys of the document's own, not member names: they
	// are taken as written.
	if _, problems := instances.Parse(f.Instances, f.schema(t), f.catalogue()); len(problems) > 0 {
		t.Errorf("the fixture: %v", problems)
	}
}

// TestAMaterialWithoutAffinitiesIsServedAnEmptyList: leaving affinity out, or writing null, is a
// material that pulls nothing. The document clients are served spells that as [], which every
// reader takes, and never as null.
func TestAMaterialWithoutAffinitiesIsServedAnEmptyList(t *testing.T) {
	f := readFixture(t)
	for name, edit := range map[string]func(m map[string]any){
		"left out": func(m map[string]any) { delete(m, "affinity") },
		"null":     func(m map[string]any) { m["affinity"] = nil },
	} {
		var doc map[string]any
		if err := json.Unmarshal(f.Instances, &doc); err != nil {
			t.Fatal(err)
		}
		edit(dig(doc, "materials", "resource.water_essence"))
		raw, _ := json.Marshal(doc)
		r, problems := instances.Parse(raw, f.schema(t), f.catalogue())
		if len(problems) > 0 {
			t.Fatalf("%s: %v", name, problems)
		}
		var served struct {
			Materials map[string]struct {
				Affinity json.RawMessage `json:"affinity"`
			} `json:"materials"`
		}
		if err := json.Unmarshal(r.Document(), &served); err != nil {
			t.Fatal(err)
		}
		if got := string(served.Materials["resource.water_essence"].Affinity); got != "[]" {
			t.Errorf("%s: served affinity = %s, want []", name, got)
		}
		if odds := r.Odds("spell.fireball", at(0, 1, 30, 5, 8, 20, 5),
			[]instances.Material{{Item: "resource.water_essence", Amount: 2}}); len(odds) != 2 || odds[0].Weight != odds[1].Weight {
			t.Errorf("%s: a material with no affinity changed the odds: %+v", name, odds)
		}
	}
}

// TestTheServedDocumentIsSpeltOut: a number the published document leaves out is 0, and the
// document clients are served says so, so a reader that insists on every member reads what this
// service reads.
func TestTheServedDocumentIsSpeltOut(t *testing.T) {
	f := readFixture(t)
	var doc map[string]any
	if err := json.Unmarshal(f.Instances, &doc); err != nil {
		t.Fatal(err)
	}
	delete(dig(doc, "upgrade"), "unlock_every")
	delete(dig(doc, "upgrade"), "affinity_gain")
	delete(dig(doc, "upgrade", "cost"), "step")
	delete(dig(doc, "items", "spell.fireball", "secondary", 7), "weight")
	delete(dig(doc, "materials", "resource.fire_essence", "affinity", 0), "weight")
	raw, _ := json.Marshal(doc)
	r, problems := instances.Parse(raw, f.schema(t), f.catalogue())
	if len(problems) > 0 {
		t.Fatalf("a document that leaves zeros out: %v", problems)
	}
	var served map[string]any
	if err := json.Unmarshal(r.Document(), &served); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]any{
		"upgrade.unlock_every":  dig(served, "upgrade")["unlock_every"],
		"upgrade.affinity_gain": dig(served, "upgrade")["affinity_gain"],
		"upgrade.cost.step":     dig(served, "upgrade", "cost")["step"],
		"a table weight":        dig(served, "items", "spell.fireball", "secondary", 7)["weight"],
		"an affinity weight":    dig(served, "materials", "resource.fire_essence", "affinity", 0)["weight"],
	} {
		if got != float64(0) {
			t.Errorf("%s is served as %v, want 0", name, got)
		}
	}
	// And unlock_every 0 is "no level unlocks a slot".
	if levels := r.ValidTotals(0); len(levels) != 12 {
		t.Fatalf("valid totals = %v", levels)
	}
	if odds := r.Odds("spell.fireball", at(3, 1, 54, 31, 30, 20, 8), []instances.Material{{Item: "resource.water_essence", Amount: 2}}); len(odds) != 2 || odds[0].Slot != 1 {
		t.Errorf("with unlock_every left out, level 4 is not a raise of the two secondaries: %+v", odds)
	}
}

func compact(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestLoadRefusesWeightsThatCouldOverflowAClient: the disclosed weights of one roll stay inside a
// signed 32-bit integer under the largest pot the rules accept.
func TestLoadRefusesWeightsThatCouldOverflowAClient(t *testing.T) {
	f := readFixture(t)
	var doc map[string]any
	if err := json.Unmarshal(f.Instances, &doc); err != nil {
		t.Fatal(err)
	}
	dig(doc, "upgrade")["base_weight"] = 10000
	dig(doc, "upgrade")["affinity_gain"] = 1000
	for _, e := range dig(doc, "items", "spell.fireball")["secondary"].([]any) {
		if e.(map[string]any)["weight"].(float64) > 0 {
			e.(map[string]any)["weight"] = 10000
		}
	}
	raw, _ := json.Marshal(doc)
	_, problems := instances.Parse(raw, f.schema(t), f.catalogue())
	found := false
	for _, p := range problems {
		if strings.Contains(p, "instances.items.spell.fireball: the weights of one level's roll could add up to") {
			found = true
		}
	}
	if !found {
		t.Errorf("problems = %q, want the weight-sum refusal for the fireball", problems)
	}
}

// TestAffinityByKindAndAGroupNoItemScales: a material may pull one kind as well as a group, the two
// add up, and a kind whose group no item scales is rolled at the document's own numbers.
func TestAffinityByKindAndAGroupNoItemScales(t *testing.T) {
	f := readFixture(t)
	var doc map[string]any
	if err := json.Unmarshal(f.Instances, &doc); err != nil {
		t.Fatal(err)
	}
	// Kind 20 moves to a group of its own, which the fireball's scale does not list, and fire
	// pulls it by kind (50) on top of whatever it gives the group (nothing).
	dig(doc, "kinds", "20")["group"] = "body"
	dig(doc, "materials", "resource.fire_essence")["affinity"] = []any{
		map[string]any{"group": "power", "weight": 100}, map[string]any{"kind": 20, "weight": 50},
	}
	raw, _ := json.Marshal(doc)
	r, problems := instances.Parse(raw, f.schema(t), f.catalogue())
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	if limit, _ := r.Cap("spell.fireball", 20); limit != 50 {
		t.Errorf("cap of kind 20 = %d, want the unscaled 50", limit)
	}
	// Slots: kind 31 (power) and kind 20 (body). 4 fire: 100 x 4 + 3 x 4 x 100 = 1600, and
	// 100 x 4 + 3 x 4 x 50 = 1000.
	odds := r.Odds("spell.fireball", at(2, 1, 40, 31, 30, 20, 8), pot("fire", 4))
	if len(odds) != 2 || odds[0].Weight != 1600 || odds[1].Weight != 1000 {
		t.Errorf("odds = %+v, want 1600 for the group and 1000 for the kind", odds)
	}
	// Water gives neither: the base weight alone.
	odds = r.Odds("spell.fireball", at(2, 1, 40, 31, 30, 20, 8), pot("water", 4))
	if len(odds) != 2 || odds[0].Weight != 400 || odds[1].Weight != 400 {
		t.Errorf("odds = %+v, want 400 and 400", odds)
	}
	// And the rise of kind 20 is its unscaled step: 5 at tier 100, where the scaled one was 4.
	s := &script{t: t, values: []int64{2599, 3}}
	_, steps, err := r.Upgrade("spell.fireball", at(2, 1, 40, 31, 30, 20, 8), pot("fire", 4), s.draw)
	if err != nil || steps[0].Rolled == nil || steps[0].Rolled.Kind != 20 || steps[0].Rolled.Add != 5 {
		t.Errorf("rolled = %+v, %v; want kind 20 raised by 5", steps[0].Rolled, err)
	}
}

// TestAStoredLevelOutsideItsRangeIsRefusedCleanly: a copy whose level is below 0 or above
// max_level is not a state the service writes, and nothing may be indexed by it. It is a refusal
// (the same one a copy at the cap gets on the route), never a panic, and it draws nothing.
func TestAStoredLevelOutsideItsRangeIsRefusedCleanly(t *testing.T) {
	r := loadRules(t)
	never := func(int64) int64 { t.Fatal("a refused upgrade drew"); return 0 }
	for _, level := range []int64{-1, -90, 13, 1 << 40} {
		cur := at(level, 1, 40, 31, 30, 20, 8)
		for _, p := range [][]instances.Material{pot("fire", 2), pot("fire", 90), nil} {
			next, steps, err := r.Upgrade("spell.fireball", cur, p, never)
			if !errors.Is(err, instances.ErrInvalidLevel) || !errors.Is(err, instances.ErrMaxLevel) || next != nil || steps != nil {
				t.Errorf("level %d: Upgrade = %v, %v, %v; want ErrInvalidLevel (which is an ErrMaxLevel) and nothing", level, next, steps, err)
			}
			if odds := r.Odds("spell.fireball", cur, p); odds != nil {
				t.Errorf("level %d: Odds = %+v, want nil", level, odds)
			}
		}
		if got := r.ValidTotals(level); len(got) != 0 {
			t.Errorf("ValidTotals(%d) = %v, want none", level, got)
		}
	}
	// The cap itself is the ordinary refusal, not the invalid one.
	if _, _, err := r.Upgrade("spell.fireball", at(12, 1, 112), pot("fire", 2), never); !errors.Is(err, instances.ErrMaxLevel) || errors.Is(err, instances.ErrInvalidLevel) {
		t.Errorf("level 12: err = %v, want ErrMaxLevel and not ErrInvalidLevel", err)
	}
}

// TestLoadRequiresTheLevelToCountFromZero: the level attribute must declare min 0. A declaration
// that left the minimum open, or put it below 0, would admit a copy no pot can be priced for.
func TestLoadRequiresTheLevelToCountFromZero(t *testing.T) {
	f := readFixture(t)
	for name, min := range map[string]*int64{"no min": nil, "a negative min": ptrTo(-5)} {
		decl := map[string]attrs.Spec{}
		for k, v := range f.ItemAttrs {
			decl[k] = v
		}
		level := decl["level"]
		level.Min = min
		decl["level"] = level
		schema, problems := attrs.Declare(decl)
		if len(problems) > 0 {
			t.Fatal(problems)
		}
		r, problems := instances.Parse(f.Instances, schema, f.catalogue())
		if r != nil || len(problems) != 1 || !strings.Contains(problems[0], `instances.fields.level: "level" must declare min 0`) {
			t.Errorf("%s: problems = %q, want the level refusal alone", name, problems)
		}
	}
}

func ptrTo(v int64) *int64 { return &v }

// TestLoadRefusesACollectionTooLargeForARoster: every instanced item's id and one entry per copy
// must fit the 128 entries a roster holds per player.
func TestLoadRefusesACollectionTooLargeForARoster(t *testing.T) {
	f := readFixture(t)
	var doc map[string]any
	if err := json.Unmarshal(f.Instances, &doc); err != nil {
		t.Fatal(err)
	}
	doc["max_per_item"] = 14 // nine items of up to 14 copies: 9 x 15 = 135 entries
	raw, _ := json.Marshal(doc)
	_, problems := instances.Parse(raw, f.schema(t), f.catalogue())
	if len(problems) != 1 || !strings.Contains(problems[0], "instances.max_per_item: 9 instanced items of up to 14 copies each is 135 roster entries") {
		t.Errorf("problems = %q, want the roster refusal alone", problems)
	}
	doc["max_per_item"] = 13 // 9 x 14 = 126
	raw, _ = json.Marshal(doc)
	if _, problems := instances.Parse(raw, f.schema(t), f.catalogue()); len(problems) != 0 {
		t.Errorf("13 copies of nine items fit and were refused: %q", problems)
	}
}

// TestStoredKindsThatAreNotKindsReadAsEmpty: a stored kind below 1 or above what the kind
// attributes hold is an empty stat, so an unlock may fill its slot; a kind in range that the
// rules do not declare stays on the copy and never rises.
func TestStoredKindsThatAreNotKindsReadAsEmpty(t *testing.T) {
	r := loadRules(t)
	if r.KindLimit() != 255 {
		t.Fatalf("kind limit = %d, want 255, the max of the kind attributes", r.KindLimit())
	}
	// Slot 2 holds kind 300 (not a kind), slot 3 holds kind 99 (in range, undeclared).
	cur := at(3, 1, 54, 31, 30, 300, 77, 99, 12)
	s := &script{t: t, values: []int64{0, 0}}
	next, steps, err := r.Upgrade("spell.fireball", cur, pot("fire", 5), s.draw)
	if err != nil {
		t.Fatal(err)
	}
	// Level 4 unlocks into the first empty slot, which is slot 2.
	if got := steps[0].Rolled; got == nil || !got.Unlock || got.Slot != 2 {
		t.Fatalf("rolled = %+v, want an unlock into slot 2", got)
	}
	if n := ints(next); n[5] == 300 || n[5] == 0 || n[7] != 99 || n[8] != 12 {
		t.Errorf("attrs = %v: slot 2 should hold the unlocked kind and slot 3 keep its undeclared kind 99 at 12", n)
	}
	// The undeclared kind is never a candidate of a raise.
	for _, o := range r.Odds("spell.fireball", next, pot("fire", 6)) {
		if o.Kind == 99 {
			t.Errorf("an undeclared kind is a raise candidate: %+v", o)
		}
	}
	// A primary that is not a kind gains nothing, and the level still rises.
	next, steps, err = r.Upgrade("spell.fireball", at(0, 0, 40, 31, 30), pot("fire", 2), func(int64) int64 { return 0 })
	if err != nil || steps[0].Primary.Add != 0 || next.Int("level") != 1 {
		t.Errorf("a copy with no primary: steps %+v, level %d, %v", steps, next.Int("level"), err)
	}
}

// TestLoadRefusesADescriptorThatCouldNotFitARoster: an item id long enough that a copy's
// descriptor could pass the roster's entry limit is refused at load rather than dropped at match
// start.
func TestLoadRefusesADescriptorThatCouldNotFitARoster(t *testing.T) {
	f := readFixture(t)
	long := "spell." + strings.Repeat("x", 70)
	var doc map[string]any
	if err := json.Unmarshal(f.Instances, &doc); err != nil {
		t.Fatal(err)
	}
	move(doc, "items", "spell.fireball", long)
	raw, _ := json.Marshal(doc)
	catalogue := func(id string) (bool, bool) {
		if id == long {
			return false, true
		}
		return f.catalogue()(id)
	}
	_, problems := instances.Parse(raw, f.schema(t), catalogue)
	if len(problems) != 1 || !strings.Contains(problems[0], "roster descriptor could reach") {
		t.Errorf("problems = %q, want the descriptor length refusal alone", problems)
	}
}

// dig walks a decoded document by map keys and list indexes and returns the object it reaches.
func dig(doc map[string]any, path ...any) map[string]any {
	var cur any = doc
	for _, step := range path {
		switch s := step.(type) {
		case string:
			cur = cur.(map[string]any)[s]
		case int:
			cur = cur.([]any)[s]
		}
	}
	return cur.(map[string]any)
}

// move renames one key of the object at doc[section].
func move(doc map[string]any, section, from, to string) {
	m := doc[section].(map[string]any)
	m[to] = m[from]
	delete(m, from)
}
