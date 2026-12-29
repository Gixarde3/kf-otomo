package rules

import (
	"strings"
	"testing"
)

// TestAllowsCount: a pool sells up to the generic ceiling, and above it only the one bundle it
// declared. This is the rule that stops an eleven-pull on a plain pool and permits it on the pool
// that priced it.
func TestAllowsCount(t *testing.T) {
	const maxRoll = 10
	cases := []struct {
		name  string
		pool  Pool
		count int64
		want  bool
	}{
		{"one draw", Pool{ID: "pool.standard"}, 1, true},
		{"a ten-pull", Pool{ID: "pool.standard"}, 10, true},
		{"eleven on a pool that sells singles", Pool{ID: "pool.standard"}, 11, false},
		{"the declared bundle of eleven", Pool{ID: "pool.eleven", Bundle: &Bundle{Count: 11}}, 11, true},
		{"eleven on a bundle of twelve", Pool{ID: "pool.twelve", Bundle: &Bundle{Count: 12}}, 11, false},
		{"the declared bundle of twelve", Pool{ID: "pool.twelve", Bundle: &Bundle{Count: 12}}, 12, true},
		{"zero", Pool{ID: "pool.standard"}, 0, false},
		{"negative", Pool{ID: "pool.standard"}, -1, false},
	}
	for _, tc := range cases {
		if got := tc.pool.AllowsCount(tc.count, maxRoll); got != tc.want {
			t.Errorf("%s: AllowsCount(%d) = %v, want %v", tc.name, tc.count, got, tc.want)
		}
	}
}

// bundleTestSet is the smallest rule set a pool can be validated against: one currency, one item.
func bundleTestSet() *Set {
	return &Set{
		known: map[string]bool{"gem": true},
		items: map[string]Item{"item:1": {ID: "item:1"}},
		pools: map[string]Pool{},
	}
}

// bundleDoc is a pool that is valid in every respect except the bundle under test.
func bundleDoc(count int64) gachaDocument {
	return gachaDocument{Pools: []Pool{{
		ID:      "pool.eleven",
		Cost:    []Granted{{Currency: "gem", Amount: 300}},
		Entries: []Entry{{Item: "item:1", Weight: 1}},
		Bundle:  &Bundle{Count: count},
	}}}
}

// TestGachaAcceptsABundle: a pool that declares an eleven-pull loads, and the bundle survives into
// the set - the document in the wild carries exactly this and was refused for want of the field.
func TestGachaAcceptsABundle(t *testing.T) {
	set := bundleTestSet()
	if problems := set.loadGachaDocument(bundleDoc(11)); len(problems) != 0 {
		t.Fatalf("loadGachaDocument reported %v, want no problems", problems)
	}
	pool, ok := set.Pool("pool.eleven")
	if !ok {
		t.Fatal("the pool was not stored")
	}
	if pool.Bundle == nil || pool.Bundle.Count != 11 {
		t.Errorf("Bundle = %+v, want a count of 11", pool.Bundle)
	}
	if !pool.AllowsCount(11, 10) {
		t.Error("the loaded pool does not sell its own bundle")
	}
}

// TestGachaRefusesANonsenseBundle: a bundle of one is a single draw wearing a word, and a bundle
// past the ceiling is a transaction nobody priced. Both are refused at load, naming the range.
func TestGachaRefusesANonsenseBundle(t *testing.T) {
	for _, count := range []int64{0, 1, -5, MaxBundleCount + 1} {
		set := bundleTestSet()
		problems := set.loadGachaDocument(bundleDoc(count))
		if len(problems) != 1 {
			t.Errorf("bundle of %d: %v, want exactly one problem", count, problems)
			continue
		}
		if !strings.Contains(problems[0], "bundle is 2-100") {
			t.Errorf("bundle of %d: problem %q does not name the range", count, problems[0])
		}
	}
}

// TestGachaWithoutABundleStillLoads: the field is optional, so every pool that never declares one
// keeps loading exactly as it did.
func TestGachaWithoutABundleStillLoads(t *testing.T) {
	set := bundleTestSet()
	doc := bundleDoc(11)
	doc.Pools[0].Bundle = nil
	if problems := set.loadGachaDocument(doc); len(problems) != 0 {
		t.Fatalf("loadGachaDocument reported %v, want no problems", problems)
	}
	pool, _ := set.Pool("pool.eleven")
	if pool.AllowsCount(11, 10) {
		t.Error("a pool without a bundle sells eleven draws")
	}
}

// TestAllowsCountDeclaredMax: a pool's max_count replaces the default, and the bundle is still
// sold on top of it.
func TestAllowsCountDeclaredMax(t *testing.T) {
	cases := []struct {
		name  string
		pool  Pool
		count int64
		want  bool
	}{
		{"singles only, one", Pool{MaxCount: 1}, 1, true},
		{"singles only, two", Pool{MaxCount: 1}, 2, false},
		{"singles only keeps its bundle", Pool{MaxCount: 1, Bundle: &Bundle{Count: 11}}, 11, true},
		{"singles only refuses other sizes", Pool{MaxCount: 1, Bundle: &Bundle{Count: 11}}, 10, false},
		{"wider than the default", Pool{MaxCount: 25}, 25, true},
		{"above a wider max", Pool{MaxCount: 25}, 26, false},
		{"default max", Pool{}, 10, true},
		{"above the default max", Pool{}, 11, false},
	}
	for _, tc := range cases {
		if got := tc.pool.AllowsCount(tc.count, 10); got != tc.want {
			t.Errorf("%s: AllowsCount(%d) = %v, want %v", tc.name, tc.count, got, tc.want)
		}
	}
}

func policyDoc(maxCount int64, pity Pity) gachaDocument {
	return gachaDocument{Pools: []Pool{{
		ID:       "pool.p",
		Cost:     []Granted{{Currency: "gem", Amount: 1}},
		Entries:  []Entry{{Item: "item:1", Weight: 1, Rarity: "a"}},
		MaxCount: maxCount,
		Pity:     pity,
	}}}
}

func TestGachaMaxCountBounds(t *testing.T) {
	for _, tc := range []struct {
		max int64
		ok  bool
	}{{0, true}, {1, true}, {100, true}, {-1, false}, {101, false}} {
		problems := bundleTestSet().loadGachaDocument(policyDoc(tc.max, Pity{}))
		if (len(problems) == 0) != tc.ok {
			t.Errorf("max_count %d: problems %v, want ok=%v", tc.max, problems, tc.ok)
		}
	}
}

func TestGachaPityTargets(t *testing.T) {
	two := gachaDocument{Pools: []Pool{{
		ID:      "pool.p",
		Cost:    []Granted{{Currency: "gem", Amount: 1}},
		Entries: []Entry{{Item: "item:1", Weight: 1, Rarity: "a"}},
		Pity:    Pity{After: 3, Rarities: []string{"a", "b", "z"}},
	}}}
	// "b" and "z" are carried by no entry: one problem per missing label.
	if got := bundleTestSet().loadGachaDocument(two); len(got) != 2 {
		t.Errorf("two missing labels gave %d problems %v, want 2", len(got), got)
	}
	for name, pity := range map[string]Pity{
		"both forms":   {After: 1, Rarity: "a", Rarities: []string{"a"}},
		"empty label":  {After: 1, Rarities: []string{"a", ""}},
		"duplicate":    {After: 1, Rarities: []string{"a", "a"}},
		"missing only": {After: 1, Rarities: []string{"q"}},
	} {
		if got := bundleTestSet().loadGachaDocument(policyDoc(0, pity)); len(got) != 1 {
			t.Errorf("%s: %d problems %v, want 1", name, len(got), got)
		}
	}
	// After 0 does not require the labels to exist; a valid set loads and Targets reports it.
	if got := bundleTestSet().loadGachaDocument(policyDoc(0, Pity{Rarities: []string{"q"}})); len(got) != 0 {
		t.Errorf("after 0 with an unmatched label: %v, want none", got)
	}
	set := bundleTestSet()
	if got := set.loadGachaDocument(policyDoc(0, Pity{After: 1, Rarities: []string{"a"}})); len(got) != 0 {
		t.Fatalf("valid set refused: %v", got)
	}
	pool, _ := set.Pool("pool.p")
	if tg := pool.Pity.Targets(); len(tg) != 1 || tg[0] != "a" || !pool.Pity.Hits("a") || pool.Pity.Hits("b") {
		t.Errorf("Targets %v", tg)
	}
	if tg := (Pity{Rarity: "x"}).Targets(); len(tg) != 1 || tg[0] != "x" {
		t.Errorf("single form Targets %v", tg)
	}
}

// TestPriceOf: the declared bundle costs its own price when it names one; any other count, and a
// bundle with no price, cost the pool's cost times the count.
func TestPriceOf(t *testing.T) {
	priced := Pool{ID: "p", Cost: []Granted{{Currency: "gem", Amount: 300}},
		Bundle: &Bundle{Count: 11, Cost: []Granted{{Currency: "gem", Amount: 3000}}}}
	scaled := Pool{ID: "s", Cost: []Granted{{Currency: "gem", Amount: 300}}, Bundle: &Bundle{Count: 11}}
	cases := []struct {
		name  string
		pool  Pool
		count int64
		want  int64
	}{
		{"the priced bundle", priced, 11, 3000},
		{"a smaller count on the priced pool", priced, 3, 900},
		{"a bundle with no price", scaled, 11, 3300},
		{"one draw", scaled, 1, 300},
	}
	for _, tc := range cases {
		got := tc.pool.PriceOf(tc.count)
		if len(got) != 1 || got[0].Amount != tc.want {
			t.Errorf("%s: PriceOf(%d) = %+v, want %d gem", tc.name, tc.count, got, tc.want)
		}
	}
	// PriceOf hands out a copy: scaling it must not touch the pool.
	priced.PriceOf(11)[0].Amount = 1
	if priced.Bundle.Cost[0].Amount != 3000 {
		t.Error("PriceOf returned the pool's own bundle cost slice")
	}
}

// TestGachaRefusesAnInvalidBundleCost: a bundle price follows the pool cost's rules.
func TestGachaRefusesAnInvalidBundleCost(t *testing.T) {
	for name, cost := range map[string][]Granted{
		"unknown currency": {{Currency: "gold", Amount: 1}},
		"zero amount":      {{Currency: "gem", Amount: 0}},
	} {
		set := bundleTestSet()
		doc := bundleDoc(11)
		doc.Pools[0].Bundle.Cost = cost
		problems := set.loadGachaDocument(doc)
		if len(problems) != 1 || !strings.Contains(problems[0], "invalid bundle cost") {
			t.Errorf("%s: %v, want one invalid bundle cost problem", name, problems)
		}
	}
	set := bundleTestSet()
	doc := bundleDoc(11)
	doc.Pools[0].Bundle.Cost = []Granted{{Currency: "gem", Amount: 3000}}
	if problems := set.loadGachaDocument(doc); len(problems) != 0 {
		t.Errorf("a valid bundle cost: %v", problems)
	}
}
