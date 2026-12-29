package experiment

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"
)

func serveDoc() Document {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return Document{Experiments: []Definition{
		{
			ID: "all_in", Salt: "all-in-salt-1",
			Variants: []Variant{{ID: "control", Weight: 5000}, {ID: "b", Weight: 5000}},
			StartsAt: start, EndsAt: start.Add(28 * 24 * time.Hour),
		},
		{
			ID: "nobody", Salt: "nobody-salt-1",
			Variants: []Variant{{ID: "control", Weight: 0}, {ID: "b", Weight: 0}},
			StartsAt: start, EndsAt: start.Add(28 * 24 * time.Hour),
		},
		{
			ID: "targeted", Salt: "targeted-salt-1", Eligibility: "player.days_since_signup < 1",
			Variants: []Variant{{ID: "control", Weight: 5000}, {ID: "b", Weight: 5000}},
			StartsAt: start, EndsAt: start.Add(28 * 24 * time.Hour),
		},
	}}
}

// TestAssignmentsServeRunningExperiments: a player is served the experiments that are inside their
// window and put the player's bucket in a variant (the variant is Assign's); a conditional one is
// served only as its ConditionalVariant answers.
func TestAssignmentsServeRunningExperiments(t *testing.T) {
	doc := serveDoc()
	start := doc.Experiments[0].StartsAt
	for _, tt := range []struct {
		at   time.Time
		want int
	}{
		{start.Add(-time.Second), 0},
		{start, 1},
		{start.Add(27 * 24 * time.Hour), 1},
		{doc.Experiments[0].EndsAt, 0},
	} {
		got := Assignments(doc, "player-1", tt.at, nil)
		if len(got) != tt.want {
			t.Fatalf("Assignments at %v = %v, want %d", tt.at, got, tt.want)
		}
		if tt.want == 1 && (got[0].Experiment != "all_in" || got[0].Variant != Assign(doc.Experiments[0], "player-1")) {
			t.Errorf("Assignments = %v, want all_in with Assign's variant", got)
		}
	}

	asked := ""
	got := Assignments(doc, "player-1", start, func(d Definition) string {
		asked += d.ID
		return "b"
	})
	if asked != "targeted" || len(got) != 2 || got[1] != (Assignment{"targeted", "b"}) {
		t.Errorf("with a conditional answer: asked %q, got %v; want only targeted asked, and served as answered", asked, got)
	}
	if !doc.Experiments[2].Conditional() || doc.Experiments[0].Conditional() {
		t.Error("Conditional does not follow the eligibility expression")
	}
}

func TestResolveVariantPoints(t *testing.T) {
	var doc any
	if err := json.Unmarshal([]byte(`{
		"offers": [
			{"id": "gems", "price": 100, "label": "Gems",
			 "$experiment": "price_test",
			 "$variants": {"cheap": {"price": 80}, "bundle": {"price": 90, "extra": {"$experiment": "inner", "$variants": {"on": {"n": 2}}, "n": 1}}}}
		],
		"title": "Shop"
	}`), &doc); err != nil {
		t.Fatal(err)
	}
	enc := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	for _, tt := range []struct {
		name string
		as   []Assignment
		want string
	}{
		{"not enrolled", nil, `{"offers":[{"id":"gems","label":"Gems","price":100}],"title":"Shop"}`},
		{"cheap", []Assignment{{"price_test", "cheap"}}, `{"offers":[{"id":"gems","label":"Gems","price":80}],"title":"Shop"}`},
		{"unlisted variant", []Assignment{{"price_test", "control"}}, `{"offers":[{"id":"gems","label":"Gems","price":100}],"title":"Shop"}`},
		{"nested", []Assignment{{"price_test", "bundle"}, {"inner", "on"}}, `{"offers":[{"extra":{"n":2},"id":"gems","label":"Gems","price":90}],"title":"Shop"}`},
	} {
		if got := enc(Resolve(doc, VariantLookup(tt.as))); got != tt.want {
			t.Errorf("%s: Resolve = %s, want %s", tt.name, got, tt.want)
		}
	}
	// The input is not modified.
	if got := enc(doc); !json.Valid([]byte(got)) || !reflect.DeepEqual(Points(doc)[0].Variants, []string{"bundle", "cheap"}) {
		t.Errorf("the document changed or lost its point: %s", got)
	}
}

func TestPointsFindsAndChecksEveryPoint(t *testing.T) {
	var doc any
	if err := json.Unmarshal([]byte(`{
		"a": {"$experiment": "x", "$variants": {"v": {"k": 1}}},
		"b": [{"$experiment": "y"}],
		"c": {"$variants": {"v": {}}},
		"d": {"$experiment": 3, "$variants": {}},
		"e": {"$experiment": "z", "$variants": {"v": 2}},
		"f~/g": {"$experiment": "w", "$variants": []}
	}`), &doc); err != nil {
		t.Fatal(err)
	}
	got := Points(doc)
	want := []struct{ ptr, exp, bad string }{
		{"/a", "x", ""},
		{"/b/0", "y", "$experiment without $variants"},
		{"/c", "", "$variants without $experiment"},
		{"/d", "", "$experiment is not an experiment id"},
		{"/e", "z", "$variants/v is not an object"},
		{"/f~0~1g", "w", "$variants is not an object"},
	}
	if len(got) != len(want) {
		t.Fatalf("Points = %+v, want %d points", got, len(want))
	}
	for i, w := range want {
		if got[i].Pointer != w.ptr || got[i].Experiment != w.exp || got[i].Malformed != w.bad {
			t.Errorf("point %d = %+v, want %+v", i, got[i], w)
		}
	}
}

func TestForbiddenPoint(t *testing.T) {
	for _, tt := range []struct {
		ns, ptr string
		bad     bool
	}{
		{"economy.gacha", "/pools/0/entries", true},
		{"economy.trust", "", true},
		{"economy.rules", "", true},
		{"economy.rules", "/classes/daily", true},
		{"economy.rules", "/currencies", false},
		{"economy.shop", "/offers/0", false},
		{"economy.store_products", "/products/0/grants", true},
		{"ui.presentation", "/onboarding", false},
	} {
		if _, bad := ForbiddenPoint(tt.ns, tt.ptr); bad != tt.bad {
			t.Errorf("ForbiddenPoint(%q, %q) = %v, want %v", tt.ns, tt.ptr, bad, tt.bad)
		}
	}
}

// pointsPath is the resolution vectors every implementation of the rule replays, the SDK's
// included.
const pointsPath = "../../../../testdata/experiment_variant_points.json"

func TestVariantPointVectors(t *testing.T) {
	raw, err := os.ReadFile(pointsPath)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			Name        string            `json:"name"`
			Assignments map[string]string `json:"assignments"`
			Document    any               `json:"document"`
			Want        any               `json:"want"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range file.Cases {
		var as []Assignment
		for e, v := range c.Assignments {
			as = append(as, Assignment{Experiment: e, Variant: v})
		}
		if got := Resolve(c.Document, VariantLookup(as)); !reflect.DeepEqual(got, c.Want) {
			t.Errorf("%s: Resolve = %v, want %v", c.Name, got, c.Want)
		}
	}
}
