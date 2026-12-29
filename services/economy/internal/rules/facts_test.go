package rules

import (
	"strings"
	"testing"
)

const factRulesDoc = `{
  "currencies": ["coin"],
  "classes": {
    "mission.small": [{"currency": "coin", "amount": 10}],
    "mission.big": [{"currency": "coin", "amount": 40}]
  }
}`

const factDeclarations = `"facts": {
  "match.ended": {"fields": {"won": "boolean", "mode": "text", "score": "integer", "duration_s": "integer", "ratio": "number", "at": "timestamp"}},
  "points.earned": {"fields": {"points": "integer"}}
}`

// loadFactsTasks loads the facts document with the given track list.
func loadFactsTasks(t *testing.T, tracks string) (*Set, error) {
	t.Helper()
	tasks := `{` + factDeclarations + `, "tracks": [` + tracks + `]}`
	return Load(map[string][]byte{
		NamespaceRules: []byte(factRulesDoc),
		NamespaceTasks: []byte(tasks),
	}, "", "test")
}

// TestLoadAcceptsDeclaredFactsAndMeasures: a document with declared facts, every measure and a
// legacy counter loads, and a counter track is normalised into the fact it is sugar for.
func TestLoadAcceptsDeclaredFactsAndMeasures(t *testing.T) {
	set, err := loadFactsTasks(t, `
	  {"id": "flag.wins.5", "on": "match.ended",
	   "when": {"all": [{"field": "won", "eq": true}, {"field": "mode", "eq": "flag"}]},
	   "measure": {"count": 1}, "term": {"kind": "lifetime"},
	   "steps": [{"target": 5, "class": "mission.small"}]},
	  {"id": "points.week", "on": "points.earned", "measure": {"sum": "points"},
	   "term": {"kind": "weekly"}, "steps": [{"target": 1000, "class": "mission.big"}]},
	  {"id": "longest", "on": "match.ended", "measure": {"max": "duration_s"},
	   "term": {"kind": "lifetime"}, "steps": [{"target": 300, "class": "mission.big"}]},
	  {"id": "legacy.wins", "counter": "battle.win", "term": {"kind": "lifetime"},
	   "steps": [{"target": 1, "class": "mission.small"}]}`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	fact, ok := set.Fact("match.ended")
	if !ok {
		t.Fatal("match.ended was not declared")
	}
	if fact.Fields["score"] != FieldInteger || fact.Fields["mode"] != FieldText {
		t.Errorf("match.ended fields = %v, want typed fields", fact.Fields)
	}
	if _, ok := set.Fact("match.finished"); ok {
		t.Error("an undeclared fact was found")
	}
	// A counter is an implicit fact whose field is the delta.
	counterFact, ok := set.Fact("counter.battle.win.advanced")
	if !ok || counterFact.Fields["value"] != FieldInteger {
		t.Fatalf("counter.battle.win.advanced = %+v, %v; want value:integer", counterFact, ok)
	}

	counterTrack, _ := set.Track("legacy.wins")
	if counterTrack.On != "counter.battle.win.advanced" || counterTrack.Measure == nil ||
		counterTrack.Measure.Kind() != "sum" || counterTrack.Measure.Field() != "value" {
		t.Errorf("legacy track = on %q measure %+v, want the counter fact measuring sum(value)", counterTrack.On, counterTrack.Measure)
	}
	if got := set.TracksForFact("counter.battle.win.advanced"); len(got) != 1 || got[0].ID != "legacy.wins" {
		t.Errorf("TracksForFact(counter) = %+v, want the legacy track", got)
	}
	if got := set.TracksForFact("match.ended"); len(got) != 2 {
		t.Errorf("TracksForFact(match.ended) = %d tracks, want 2", len(got))
	}

	// The all condition really is over two fields.
	cond := counterTrack.When
	if cond != nil {
		t.Error("a counter track carries a when")
	}
	flagTrack, _ := set.Track("flag.wins.5")
	values := Values{
		"won":  {Type: FieldBoolean, Bool: true},
		"mode": {Type: FieldText, Text: "flag"},
	}
	if !flagTrack.When.Match(values) {
		t.Error("won=true and mode=flag did not satisfy the all condition")
	}
	values["mode"] = Value{Type: FieldText, Text: "ctf"}
	if flagTrack.When.Match(values) {
		t.Error("mode=ctf satisfied an all over mode=flag")
	}
}

// TestLoadRefusesBadFacts: every one of these is a document the service refuses at release, where
// the person who wrote it is watching, rather than a 500 at report time.
func TestLoadRefusesBadFacts(t *testing.T) {
	good := `{"id": "t", "on": "match.ended", "measure": {"count": 1}, "term": {"kind": "lifetime"},
	  "steps": [{"target": 1, "class": "mission.small"}]}`
	cases := []struct {
		name     string
		tracks   string
		wantWhat string
	}{
		{
			name: "unknown fact",
			tracks: `{"id": "t", "on": "match.finished", "measure": {"count": 1}, "term": {"kind": "lifetime"},
			  "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "listens to unknown fact",
		},
		{
			name: "when names an undeclared field",
			tracks: `{"id": "t", "on": "match.ended", "when": {"field": "winner", "eq": true},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: `field "winner", which fact "match.ended" does not declare`,
		},
		{
			name: "eq compares an integer field to a string",
			tracks: `{"id": "t", "on": "match.ended", "when": {"field": "score", "eq": "high"},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "compares integer field with a literal that is not integer",
		},
		{
			name: "eq compares a boolean field to a number",
			tracks: `{"id": "t", "on": "match.ended", "when": {"field": "won", "eq": 1},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "compares boolean field with a literal that is not boolean",
		},
		{
			name: "in carries an element of the wrong type",
			tracks: `{"id": "t", "on": "match.ended", "when": {"field": "mode", "in": ["flag", 3]},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "compares text field with an element that is not text",
		},
		{
			name: "contains on an integer",
			tracks: `{"id": "t", "on": "match.ended", "when": {"field": "score", "contains": 1},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "contains integer field",
		},
		{
			name: "ordering a text field",
			tracks: `{"id": "t", "on": "match.ended", "when": {"field": "mode", "gte": "flag"},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "orders text field",
		},
		{
			name: "a leaf with no comparison",
			tracks: `{"id": "t", "on": "match.ended", "when": {"field": "score"},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "names no comparison",
		},
		{
			name: "sum over a text field",
			tracks: `{"id": "t", "on": "match.ended", "measure": {"sum": "mode"},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "sum and max accumulate integers",
		},
		{
			name: "sum over an undeclared field",
			tracks: `{"id": "t", "on": "match.ended", "measure": {"sum": "points"},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "which fact \"match.ended\" does not declare",
		},
		{
			name: "max over a number field",
			tracks: `{"id": "t", "on": "match.ended", "measure": {"max": "ratio"},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "sum and max accumulate integers",
		},
		{
			name: "count other than one",
			tracks: `{"id": "t", "on": "match.ended", "measure": {"count": 2},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "only 1 is supported",
		},
		{
			name: "two measures",
			tracks: `{"id": "t", "on": "match.ended", "measure": {"count": 1, "sum": "score"},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "exactly one of count, sum, max",
		},
		{
			name: "empty all",
			tracks: `{"id": "t", "on": "match.ended", "when": {"all": []},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "has an empty all",
		},
		{
			name: "counter and fact together",
			tracks: `{"id": "t", "counter": "battle.win", "on": "match.ended",
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "listens to one trigger",
		},
		{
			name: "neither trigger",
			tracks: `{"id": "t", "term": {"kind": "lifetime"},
			  "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "neither a counter nor an on fact",
		},
		{
			name: "a counter track with a when",
			tracks: `{"id": "t", "counter": "battle.win", "when": {"field": "value", "gt": 0},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "a counter is already the only condition",
		},
		{
			name: "a counter track with a measure",
			tracks: `{"id": "t", "counter": "battle.win", "measure": {"sum": "value"},
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "a counter contributes sum(value)",
		},
		{
			name:     "a measure that names nothing",
			tracks:   `{"id": "t", "on": "match.ended", "measure": {}, "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`,
			wantWhat: "exactly one of count, sum, max",
		},
	}
	for _, tc := range cases {
		_, err := loadFactsTasks(t, tc.tracks)
		if err == nil {
			t.Errorf("%s: Load accepted the document", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantWhat) {
			t.Errorf("%s: error %q does not mention %q", tc.name, err, tc.wantWhat)
		}
	}
	// The good track the table's documents are based on is accepted, so a failing case fails for
	// its own reason rather than for a fixed one.
	if _, err := loadFactsTasks(t, good); err != nil {
		t.Fatalf("the baseline track was refused: %v", err)
	}
}

// TestLoadRefusesBadFactDeclarations: the schema itself is closed and typed.
func TestLoadRefusesBadFactDeclarations(t *testing.T) {
	cases := []struct {
		name     string
		facts    string
		wantWhat string
	}{
		{"unknown field type", `{"f": {"fields": {"x": "decimal"}}}`, "has type"},
		{"bad fact name", `{"F!": {"fields": {"x": "text"}}}`, "is not 1-128 characters"},
		{"bad field name", `{"f": {"fields": {"X!": "text"}}}`, "field"},
	}
	for _, tc := range cases {
		tasks := `{"facts": ` + tc.facts + `, "tracks": []}`
		_, err := Load(map[string][]byte{
			NamespaceRules: []byte(factRulesDoc),
			NamespaceTasks: []byte(tasks),
		}, "", "test")
		if err == nil || !strings.Contains(err.Error(), tc.wantWhat) {
			t.Errorf("%s: error = %v, want one mentioning %q", tc.name, err, tc.wantWhat)
		}
	}
}

// TestLoadRefusesAFactThatShadowsACounter: a counter's implicit schema is {value: integer}, so a
// document that declares the same fact with another shape would break /progress at the first match.
// It is refused at load instead.
func TestLoadRefusesAFactThatShadowsACounter(t *testing.T) {
	tasks := `{"facts": {"counter.battle.win.advanced": {"fields": {"won": "boolean"}}},
	  "tracks": [{"id": "t", "counter": "battle.win", "term": {"kind": "lifetime"},
	    "steps": [{"target": 1, "class": "mission.small"}]}]}`
	_, err := Load(map[string][]byte{
		NamespaceRules: []byte(factRulesDoc),
		NamespaceTasks: []byte(tasks),
	}, "", "test")
	if err == nil || !strings.Contains(err.Error(), "conflict with counter") {
		t.Errorf("error = %v, want a conflict with the counter's implicit schema", err)
	}
}

// TestLoadRefusesConditionsOutsideTheBudget: depth 8 and 32 leaves are the bounds; one more of
// either is a refused document, not an evaluator that runs for a minute.
func TestLoadRefusesConditionsOutsideTheBudget(t *testing.T) {
	leaf := `{"field": "score", "gte": 0}`

	nest := leaf
	for i := 0; i < 7; i++ { // root is depth 1, so seven wraps put the leaf at depth 8
		nest = `{"all": [` + nest + `]}`
	}
	if _, err := loadFactsTasks(t, `{"id": "t", "on": "match.ended", "when": `+nest+`,
	  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`); err != nil {
		t.Fatalf("a condition at depth 8 was refused: %v", err)
	}
	tooDeep := `{"all": [` + nest + `]}`
	_, err := loadFactsTasks(t, `{"id": "t", "on": "match.ended", "when": `+tooDeep+`,
	  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`)
	if err == nil || !strings.Contains(err.Error(), "nests deeper than 8") {
		t.Errorf("a condition at depth 9: error = %v, want a depth refusal", err)
	}

	leaves := make([]string, 0, 33)
	for i := 0; i < 33; i++ {
		leaves = append(leaves, leaf)
	}
	_, err = loadFactsTasks(t, `{"id": "t", "on": "match.ended", "when": {"any": [`+strings.Join(leaves, ",")+`]},
	  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`)
	if err == nil || !strings.Contains(err.Error(), "more than 32 leaves") {
		t.Errorf("a condition with 33 leaves: error = %v, want a leaf-budget refusal", err)
	}

	if _, err := loadFactsTasks(t, `{"id": "t", "on": "match.ended", "when": {"any": [`+
		strings.Join(leaves[:32], ",")+`]}, "term": {"kind": "lifetime"},
	  "steps": [{"target": 1, "class": "mission.small"}]}`); err != nil {
		t.Fatalf("a condition with exactly 32 leaves was refused: %v", err)
	}
}
