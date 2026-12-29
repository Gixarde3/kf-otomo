package rules

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	trigClasses = `{"small":[{"currency":"gold","amount":10}],"mid":[{"currency":"gold","amount":50}],"big":[{"currency":"gold","amount":500}]}`
	trigTasks   = `{"facts":{"match_end":{"fields":{"won":"boolean","mode":"text","score":"integer"}}},"tracks":[]}`
)

// loadTriggers loads a rules document with the given kinds and triggers over the neutral tasks doc.
func loadTriggers(kinds, triggers string) (*Set, error) {
	rules := fmt.Sprintf(`{"currencies":["gold"],"classes":%s,"entitlements":%s,"entitlement_triggers":%s}`, trigClasses, kinds, triggers)
	return Load(map[string][]byte{NamespaceRules: []byte(rules), NamespaceTasks: []byte(trigTasks)}, "1", "test")
}

const trigKinds = `{"daily.box":{"classes":["small","mid"],"delay":{"min":"0s","max":"48h"}},"event.mail":{}}`

func TestTriggersLoadAndChooseTheFirstMatchingPick(t *testing.T) {
	set, err := loadTriggers(trigKinds, `[
	  {"on":"match_end","when":{"field":"won","eq":true},"kind":"daily.box","pick":[
	    {"when":{"field":"score","gte":1000},"class":"mid","delay":"1h"},
	    {"when":{"field":"score","gte":10},"class":"small","delay":"2h"},
	    {"class":"small"}]},
	  {"on":"match_end","kind":"event.mail","pick":[{"class":"big","delay":"30m"}]}]`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := set.TriggersForFact("match_end")
	if len(got) != 2 || got[0].Index != 0 || got[1].Index != 1 || len(set.TriggersForFact("other")) != 0 {
		t.Fatalf("TriggersForFact = %+v", got)
	}
	vals := func(won bool, score int64) Values {
		return Values{"won": {Type: FieldBoolean, Bool: won}, "mode": {Type: FieldText, Text: "x"}, "score": {Type: FieldInteger, Int: score}}
	}
	for _, tc := range []struct {
		score int64
		class string
		delay time.Duration
	}{{5000, "mid", time.Hour}, {50, "small", 2 * time.Hour}, {1, "small", 0}} {
		p, ok := got[0].Choose(vals(true, tc.score))
		if !ok || p.Class != tc.class || p.Delay != tc.delay {
			t.Errorf("score %d chose %+v (%v), want %s/%s", tc.score, p, ok, tc.class, tc.delay)
		}
	}
	if got[0].Matches(vals(false, 5000)) || !got[1].Matches(vals(false, 0)) {
		t.Error("Matches does not follow the trigger's own when (absent means always)")
	}
	// No pick matches: reported as not chosen.
	only, err := loadTriggers(trigKinds, `[{"on":"match_end","kind":"daily.box","pick":[{"when":{"field":"score","gte":100},"class":"mid"}]}]`)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := only.TriggersForFact("match_end")[0].Choose(vals(true, 1)); ok {
		t.Error("a pick whose condition fails was chosen")
	}
}

func TestSetWithoutTriggersIsUnchanged(t *testing.T) {
	set, err := loadTriggers(trigKinds, `[]`)
	if err != nil || len(set.EntitlementTriggers()) != 0 {
		t.Fatalf("empty list: %v %v", err, set.EntitlementTriggers())
	}
}

func TestLoadRefusesBadTriggers(t *testing.T) {
	ok := `"on":"match_end","kind":"daily.box"`
	for name, tc := range map[string]struct{ doc, want string }{
		"undeclared fact":       {`[{"on":"nope","kind":"daily.box","pick":[{"class":"small"}]}]`, "not a fact declared"},
		"implicit counter fact": {`[{"on":"counter.x.advanced","kind":"daily.box","pick":[{"class":"small"}]}]`, "not a fact declared"},
		"undeclared kind":       {`[{"on":"match_end","kind":"nope","pick":[{"class":"small"}]}]`, "not a declared entitlement kind"},
		"no pick":               {`[{` + ok + `,"pick":[]}]`, "no pick"},
		"undeclared class":      {`[{` + ok + `,"pick":[{"class":"nope"}]}]`, "not a declared reward class"},
		"class kind forbids":    {`[{` + ok + `,"pick":[{"class":"big"}]}]`, "does not allow"},
		"when names bad field":  {`[{` + ok + `,"when":{"field":"nope","eq":1},"pick":[{"class":"small"}]}]`, `field "nope"`},
		"when wrong literal":    {`[{` + ok + `,"when":{"field":"score","eq":"high"},"pick":[{"class":"small"}]}]`, "compares integer"},
		"pick when bad field":   {`[{` + ok + `,"pick":[{"when":{"field":"nope","eq":1},"class":"small"}]}]`, `field "nope"`},
		"pick when wrong type":  {`[{` + ok + `,"pick":[{"when":{"field":"won","gt":1},"class":"small"}]}]`, "orders boolean"},
		"negative delay":        {`[{` + ok + `,"pick":[{"class":"small","delay":"-1h"}]}]`, "must not be negative"},
		"delay above kind max":  {`[{` + ok + `,"pick":[{"class":"small","delay":"72h"}]}]`, "outside kind"},
		"delay not a duration":  {`[{` + ok + `,"pick":[{"class":"small","delay":"soon"}]}]`, "Go duration"},
		"unknown member":        {`[{` + ok + `,"pick":[{"class":"small"}],"cooldown":"1h"}]`, "unknown field"},
		"unknown pick member":   {`[{` + ok + `,"pick":[{"class":"small","amount":5}]}]`, "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadTriggers(trigKinds, tc.doc)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}

	var many []string
	for i := 0; i <= maxTriggers; i++ {
		many = append(many, `{"on":"match_end","kind":"daily.box","pick":[{"class":"small"}]}`)
	}
	if _, err := loadTriggers(trigKinds, "["+strings.Join(many, ",")+"]"); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("too many triggers: %v", err)
	}
	// A fact declared only by a counter track is not a fact a trigger may name.
	if _, err := Load(map[string][]byte{
		NamespaceRules: []byte(`{"currencies":["gold"],"classes":` + trigClasses + `,"entitlements":{"k":{}},"entitlement_triggers":[{"on":"match_end","kind":"k","pick":[{"class":"small"}]}]}`),
	}, "1", "t"); err == nil || !strings.Contains(err.Error(), "not a fact declared") {
		t.Errorf("no tasks document: %v", err)
	}
}

func TestLoadRefusesBadWeightsAndMeta(t *testing.T) {
	ok := `"on":"match_end","kind":"daily.box"`
	for name, tc := range map[string]struct{ doc, want string }{
		"some picks weighted":      {`[{` + ok + `,"pick":[{"class":"small","weight":1},{"class":"mid"}]}]`, "either every pick has a weight or none"},
		"zero weight":              {`[{` + ok + `,"pick":[{"class":"small","weight":0},{"class":"mid","weight":1}]}]`, "positive integer"},
		"negative weight":          {`[{` + ok + `,"pick":[{"class":"small","weight":-3}]}]`, "positive integer"},
		"fractional weight":        {`[{` + ok + `,"pick":[{"class":"small","weight":1.5}]}]`, "weight"},
		"text weight":              {`[{` + ok + `,"pick":[{"class":"small","weight":"3"}]}]`, "weight"},
		"weights over the total":   {`[{` + ok + `,"pick":[{"class":"small","weight":600000},{"class":"mid","weight":400001}]}]`, "at most 1000000"},
		"meta undeclared field":    {`[{` + ok + `,"meta":["nope"],"pick":[{"class":"small"}]}]`, `not a field of fact "match_end"`},
		"meta duplicate":           {`[{` + ok + `,"meta":["score","score"],"pick":[{"class":"small"}]}]`, "twice"},
		"meta reserved key":        {`[{` + ok + `,"meta":["fact"],"pick":[{"class":"small"}]}]`, "written by the platform"},
		"meta not a list of names": {`[{` + ok + `,"meta":{"a":"score"},"pick":[{"class":"small"}]}]`, "meta"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadTriggers(trigKinds, tc.doc)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	// The boundary is allowed.
	if _, err := loadTriggers(trigKinds, `[{`+ok+`,"meta":["score","won","mode"],"pick":[{"class":"small","weight":600000},{"class":"mid","weight":400000}]}]`); err != nil {
		t.Errorf("total exactly 1000000 with meta: %v", err)
	}
}

func TestChooseForIsFirstMatchWithoutWeightsAndDeterministicWithThem(t *testing.T) {
	set, err := loadTriggers(trigKinds, `[
	  {"on":"match_end","kind":"daily.box","pick":[{"class":"small"},{"class":"mid"}]},
	  {"on":"match_end","kind":"daily.box","pick":[
	    {"when":{"field":"score","gte":100},"class":"small","weight":1},
	    {"when":{"field":"score","lt":100},"class":"mid","weight":5},
	    {"when":{"field":"score","gte":100},"class":"mid","weight":1}]}]`)
	if err != nil {
		t.Fatal(err)
	}
	trs := set.TriggersForFact("match_end")
	vals := func(score int64) Values {
		return Values{"won": {Type: FieldBoolean}, "mode": {Type: FieldText}, "score": {Type: FieldInteger, Int: score}}
	}
	for i := 0; i < 50; i++ {
		if p, _ := trs[0].ChooseFor(vals(1), fmt.Sprintf("k%d", i)); p.Class != "small" {
			t.Fatalf("unweighted trigger chose %q, want the first match", p.Class)
		}
	}
	for i := 0; i < 50; i++ {
		key := fmt.Sprintf("k%d", i)
		a, _ := trs[1].ChooseFor(vals(500), key)
		b, _ := trs[1].ChooseFor(vals(500), key)
		if a != b {
			t.Fatalf("key %s chose %+v then %+v", key, a, b)
		}
		if p, ok := trs[1].ChooseFor(vals(5), key); !ok || p.Weight != 5 {
			t.Fatalf("score 5 can only choose the one eligible pick, got %+v", p)
		}
	}
	// The trigger index is part of the seed: the same key does not give two triggers one draw.
	differ := false
	for i := 0; i < 50 && !differ; i++ {
		key := fmt.Sprintf("k%d", i)
		x, _ := trs[1].ChooseFor(vals(500), key)
		moved := trs[1]
		moved.Index = 9
		y, _ := moved.ChooseFor(vals(500), key)
		differ = x != y
	}
	if !differ {
		t.Error("changing the trigger index never changed a draw")
	}
}
