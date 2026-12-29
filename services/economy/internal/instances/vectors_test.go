package instances_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"reflect"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/instances"
)

// vectorsPath is the file every implementation of the instance rules replays: this package (the
// authority), the C# port in the Godot SDK (sdk/csharp/Otomo.Sdk.Tests) and the game. A
// vector records every draw's n as well as the result, so two implementations cannot agree on an
// answer while disagreeing on the order they asked the random source in.
const vectorsPath = "../../../../testdata/instance_vectors.json"

// update rewrites the expectations of the vector file from this implementation:
//
//	go test ./internal/instances -run TestVectors -update
//
// A vector's inputs stay as they are in the file (its name, op, item, attrs, materials, and the r
// of each draw, reduced into range); everything else is recomputed. To add a vector, add its
// inputs to the file and run with -update. Review the diff: a changed expectation is a changed
// rule, and every other implementation has to change with it.
var update = flag.Bool("update", false, "rewrite the expectations of testdata/instance_vectors.json from this implementation")

// vectorFile is the shared file. item_attrs and items are the parts of economy.rules the block
// refers to, so the file parses on its own; rules.instances is the block.
type vectorFile struct {
	About     []string              `json:"about"`
	ItemAttrs map[string]attrs.Spec `json:"item_attrs"`
	Items     []vectorItem          `json:"items"`
	Rules     struct {
		Instances json.RawMessage `json:"instances"`
	} `json:"rules"`
	Vectors []vector `json:"vectors"`
	// Pending is vectors of the same shape that the game's implementation does not pass yet. This
	// package and the SDK replay them like the others.
	Pending []vector `json:"pending"`
	// Descriptors is a copy as the string a signed roster carries, rendered and read back.
	Descriptors []descriptorVector `json:"descriptors"`
}

// descriptorVector with an Item: rendering Item, UniqueRef and Attrs gives Text, and parsing Text
// gives them back. With Text alone: it is not a descriptor.
type descriptorVector struct {
	Name      string           `json:"name"`
	Item      string           `json:"item,omitempty"`
	UniqueRef string           `json:"unique_ref,omitempty"`
	Attrs     map[string]int64 `json:"attrs,omitempty"`
	Text      *string          `json:"text,omitempty"`
}

type vectorRules struct {
	Instances json.RawMessage `json:"instances"`
}

type vectorItem struct {
	ID        string `json:"id"`
	Stackable bool   `json:"stackable"`
	MaxStack  int64  `json:"max_stack,omitempty"`
}

// drawPair is one call of the random source: asked for [0, n), answered r.
type drawPair struct {
	N int64 `json:"n"`
	R int64 `json:"r"`
}

// vectorStep is a Step as the file writes it: a level that rolled nothing says "rolled": null,
// where the route simply leaves the member out.
type vectorStep struct {
	Level   int64                  `json:"level"`
	Primary instances.PrimaryGain  `json:"primary"`
	Odds    []instances.SlotWeight `json:"odds"`
	Rolled  *instances.Rolled      `json:"rolled"`
}

// vector is one case, inputs and expectations together. Which members are present depends on op:
//
//	increment     step, tier, scale -> add
//	primary_step  item, kind -> add, cap
//	cap           item, kind -> cap
//	odds          item, attrs, materials -> unlock, odds, total
//	grant         item, draws -> attrs
//	upgrade       item, attrs, materials, draws -> level_before, level_after, steps, attrs_after
//	              or -> error (and valid_totals for pot_not_exact)
type vector struct {
	Name string `json:"name"`
	// Rules, when present, is the rule set this one vector runs on instead of the file's: a
	// small document that isolates one rule.
	Rules *vectorRules `json:"rules,omitempty"`
	Op    string       `json:"op"`

	Step  *int64 `json:"step,omitempty"`
	Tier  *int64 `json:"tier,omitempty"`
	Scale *int64 `json:"scale,omitempty"`

	Item string `json:"item,omitempty"`
	Kind *int64 `json:"kind,omitempty"`
	Add  *int64 `json:"add,omitempty"`
	Cap  *int64 `json:"cap,omitempty"`

	Attrs     map[string]int64      `json:"attrs,omitempty"`
	Materials *[]instances.Material `json:"materials,omitempty"`

	Unlock *bool                   `json:"unlock,omitempty"`
	Odds   *[]instances.SlotWeight `json:"odds,omitempty"`
	Total  *int64                  `json:"total,omitempty"`

	Draws *[]drawPair `json:"draws,omitempty"`

	Error       string  `json:"error,omitempty"`
	ValidTotals []int64 `json:"valid_totals,omitempty"`

	LevelBefore *int64           `json:"level_before,omitempty"`
	LevelAfter  *int64           `json:"level_after,omitempty"`
	Steps       *[]vectorStep    `json:"steps,omitempty"`
	AttrsAfter  map[string]int64 `json:"attrs_after,omitempty"`
}

func toAttrs(m map[string]int64) attrs.Attrs {
	out := attrs.Attrs{}
	for k, v := range m {
		raw, _ := json.Marshal(v)
		out[k] = raw
	}
	return out
}

func fromAttrs(a attrs.Attrs) map[string]int64 {
	out := map[string]int64{}
	for k := range a {
		out[k] = a.Int(k)
	}
	return out
}

// refusalCode is the code a refusal is answered with on the route.
func refusalCode(err error) string {
	switch {
	case errors.Is(err, instances.ErrNotInstanced):
		return "not_instanced"
	case errors.Is(err, instances.ErrMaterialUnknown):
		return "material_unknown"
	case errors.Is(err, instances.ErrInvalidPot):
		return "invalid_request"
	case errors.Is(err, instances.ErrMaxLevel):
		return "instance_max_level"
	case errors.Is(err, instances.ErrPotNotExact):
		return "pot_not_exact"
	}
	return "unexpected: " + err.Error()
}

// replay answers a vector's recorded draws and records what it was asked. When refreshing, an
// answer is reduced into the range it turns out to be asked for, so the inputs of a vector can be
// written without knowing each n in advance; otherwise an answer out of range is a failure.
type replay struct {
	t       *testing.T
	name    string
	answers []drawPair
	asked   []drawPair
	refresh bool
}

func (r *replay) draw(n int64) int64 {
	i := len(r.asked)
	var v int64
	switch {
	case i < len(r.answers):
		v = r.answers[i].R
	case r.refresh:
		// Past the recorded answers: a fixed sequence, so a long climb needs no long list.
		v = int64(i+1) * 2654435761 % 1000003
	default:
		r.t.Errorf("%s: draw %d (of %d) is not in the vector", r.name, i+1, n)
	}
	if r.refresh {
		v %= n
	}
	r.asked = append(r.asked, drawPair{N: n, R: v})
	return v
}

func ptr[T any](v T) *T { return &v }

// compute runs the input half of a vector and returns the whole vector as this implementation
// answers it.
func compute(t *testing.T, r *instances.Rules, schema *attrs.Schema, in vector, refresh bool) vector {
	t.Helper()
	out := vector{Name: in.Name, Op: in.Op, Rules: in.Rules}
	if in.Rules != nil {
		r = ownRules(t, in, schema)
	}
	need := func(ok bool, what string) {
		if !ok {
			t.Fatalf("%s: a %s vector needs %s", in.Name, in.Op, what)
		}
	}
	if in.Op == "increment" {
		need(in.Step != nil && in.Tier != nil && in.Scale != nil, "step, tier and scale")
		out.Step, out.Tier, out.Scale = in.Step, in.Tier, in.Scale
		out.Add = ptr(instances.Increment(*in.Step, *in.Tier, *in.Scale))
		return out
	}
	out.Item = in.Item
	switch in.Op {
	case "primary_step":
		need(in.Kind != nil, "kind")
		out.Kind = in.Kind
		add, ok := r.PrimaryStep(in.Item, *in.Kind)
		limit, _ := r.Cap(in.Item, *in.Kind)
		need(ok, "an instanced item and a kind that can be its primary")
		out.Add, out.Cap = &add, &limit
		return out
	case "cap":
		need(in.Kind != nil, "kind")
		out.Kind = in.Kind
		limit, ok := r.Cap(in.Item, *in.Kind)
		need(ok, "an instanced item and a declared kind")
		out.Cap = &limit
		return out
	case "grant":
		rp := &replay{t: t, name: in.Name, refresh: refresh}
		if in.Draws != nil {
			rp.answers = *in.Draws
		}
		got, err := r.Grant(in.Item, rp.draw)
		if err != nil {
			t.Fatalf("%s: %v", in.Name, err)
		}
		out.Draws, out.Attrs = &rp.asked, fromAttrs(got)
		return out
	}

	need(in.Attrs != nil && in.Materials != nil, "attrs and materials")
	out.Attrs, out.Materials = in.Attrs, in.Materials
	cur := toAttrs(in.Attrs)
	switch in.Op {
	case "odds":
		odds := r.Odds(in.Item, cur, *in.Materials)
		if odds == nil {
			t.Fatalf("%s: an odds vector needs a pot the rules accept", in.Name)
		}
		var total int64
		for _, o := range odds {
			total += o.Weight
		}
		out.Unlock = ptr(len(odds) > 0 && odds[0].Slot == 0)
		out.Odds, out.Total = &odds, &total
	case "upgrade":
		rp := &replay{t: t, name: in.Name, refresh: refresh, asked: []drawPair{}}
		if in.Draws != nil {
			rp.answers = *in.Draws
		}
		next, steps, err := r.Upgrade(in.Item, cur, *in.Materials, rp.draw)
		out.Draws = &rp.asked
		if err != nil {
			out.Error = refusalCode(err)
			var inexact *instances.PotError
			if errors.As(err, &inexact) {
				out.ValidTotals = inexact.ValidTotals
			}
			return out
		}
		written := make([]vectorStep, len(steps))
		for i, s := range steps {
			written[i] = vectorStep{Level: s.Level, Primary: s.Primary, Odds: s.Odds, Rolled: s.Rolled}
		}
		out.LevelBefore, out.LevelAfter = ptr(r.Level(cur)), ptr(r.Level(next))
		out.Steps, out.AttrsAfter = &written, fromAttrs(next)
		// The weights disclosed before an upgrade are the weights its first level rolls with.
		if odds := r.Odds(in.Item, cur, *in.Materials); len(steps) > 0 && !(len(odds) == 0 && len(steps[0].Odds) == 0) && !reflect.DeepEqual(odds, steps[0].Odds) {
			t.Errorf("%s: Odds = %+v, the first step used %+v", in.Name, odds, steps[0].Odds)
		}
	default:
		t.Fatalf("%s: unknown op %q", in.Name, in.Op)
	}
	return out
}

// ownRules parses the rule set a vector carries. Its catalogue is whatever the block itself names:
// an instanced item is a possession, and a material or a dismantle grant is a stack. The file's
// item_attrs apply to every vector.
func ownRules(t *testing.T, in vector, schema *attrs.Schema) *instances.Rules {
	t.Helper()
	var named struct {
		Materials map[string]json.RawMessage `json:"materials"`
		Items     map[string]struct {
			Dismantle []instances.Grant `json:"dismantle"`
		} `json:"items"`
	}
	if err := json.Unmarshal(in.Rules.Instances, &named); err != nil {
		t.Fatalf("%s: its rules: %v", in.Name, err)
	}
	stackable := map[string]bool{}
	for id := range named.Materials {
		stackable[id] = true
	}
	for id, it := range named.Items {
		stackable[id] = false
		for _, g := range it.Dismantle {
			stackable[g.Item] = true
		}
	}
	r, problems := instances.Parse(in.Rules.Instances, schema, func(id string) (bool, bool) {
		s, ok := stackable[id]
		return s, ok
	})
	if len(problems) > 0 {
		t.Fatalf("%s: its rules do not load: %v", in.Name, problems)
	}
	return r
}

// plain decodes any JSON-encodable value into maps, lists and numbers, so two vectors compare by
// what they say and not by how they are typed.
func plain(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestVectors replays the shared vector file: every vector, recomputed from its inputs, must be
// exactly what the file says. With -update the file's expectations are rewritten first.
func TestVectors(t *testing.T) {
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read the vectors: %v", err)
	}
	var f vectorFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		t.Fatalf("decode the vectors: %v", err)
	}
	// What the file literally says, to compare against: decoding into the struct above would
	// hide a member this test does not know.
	var literal struct {
		Vectors []any `json:"vectors"`
		Pending []any `json:"pending"`
	}
	if err := json.Unmarshal(raw, &literal); err != nil {
		t.Fatal(err)
	}

	if *update {
		// The rules travel with the file, and they are the example document's.
		fx := readFixture(t)
		f.ItemAttrs = fx.ItemAttrs
		f.Items = nil
		for _, it := range fx.Items {
			f.Items = append(f.Items, vectorItem{ID: it.ID, Stackable: it.Stackable, MaxStack: it.MaxStack})
		}
		f.Rules.Instances = loadRules(t).Document()
	}

	schema, problems := attrs.Declare(f.ItemAttrs)
	if len(problems) > 0 {
		t.Fatalf("the vectors' item_attrs: %v", problems)
	}
	r, problems := instances.Parse(f.Rules.Instances, schema, func(id string) (bool, bool) {
		for _, it := range f.Items {
			if it.ID == id {
				return it.Stackable, true
			}
		}
		return false, false
	})
	if len(problems) > 0 {
		t.Fatalf("the vectors' rules: %v", problems)
	}
	if fx := loadRules(t); string(fx.Document()) != string(r.Document()) {
		t.Error("the vectors' rules are not services/economy/testdata/economy.rules.json's instances block; run with -update")
	}

	if *update {
		for i, v := range f.Vectors {
			f.Vectors[i] = compute(t, r, schema, v, true)
		}
		for i, v := range f.Pending {
			f.Pending[i] = compute(t, r, schema, v, true)
		}
		for i, d := range f.Descriptors {
			if d.Item != "" {
				f.Descriptors[i].Text = ptr(r.Descriptor(d.Item, d.UniqueRef, toAttrs(d.Attrs)))
			}
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", " ")
		if err := enc.Encode(f); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vectorsPath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}

	ops := map[string]int{}
	names := map[string]bool{}
	refusals := 0
	replayAll := func(vectors []vector, literal []any) {
		for i, v := range vectors {
			if names[v.Name] {
				t.Errorf("two vectors are named %q", v.Name)
			}
			names[v.Name] = true
			ops[v.Op]++
			got := compute(t, r, schema, v, false)
			if got.Error != "" {
				refusals++
			}
			if want, have := literal[i], plain(t, got); !reflect.DeepEqual(want, have) {
				w, _ := json.Marshal(want)
				h, _ := json.Marshal(have)
				t.Errorf("%s\n in the file: %s\n    computed: %s", v.Name, w, h)
			}
		}
	}
	replayAll(f.Vectors, literal.Vectors)
	replayAll(f.Pending, literal.Pending)

	if len(f.Descriptors) == 0 {
		t.Error("the vector file has no descriptors")
	}
	rendered, refused := 0, 0
	for _, d := range f.Descriptors {
		if d.Text == nil {
			t.Errorf("descriptor %q has no text", d.Name)
			continue
		}
		item, uniqueRef, got, ok := r.ParseDescriptor(*d.Text)
		if d.Item == "" {
			refused++
			if ok {
				t.Errorf("descriptor %q: %q parsed as %s %s %v; it is not a descriptor", d.Name, *d.Text, item, uniqueRef, fromAttrs(got))
			}
			continue
		}
		rendered++
		if text := r.Descriptor(d.Item, d.UniqueRef, toAttrs(d.Attrs)); text != *d.Text {
			t.Errorf("descriptor %q renders %q, want %q", d.Name, text, *d.Text)
		}
		if !ok || item != d.Item || uniqueRef != d.UniqueRef || !reflect.DeepEqual(fromAttrs(got), d.Attrs) {
			t.Errorf("descriptor %q: %q parses as %v %q %q %v, want %q %q %v", d.Name, *d.Text, ok, item, uniqueRef, fromAttrs(got), d.Item, d.UniqueRef, d.Attrs)
		}
		// Whatever it describes, it is a roster entry.
		if !rosterItemPattern.MatchString(*d.Text) || len(*d.Text) > rosterMaxItemLength {
			t.Errorf("descriptor %q: %q is not a roster entry", d.Name, *d.Text)
		}
	}
	if rendered == 0 || refused == 0 {
		t.Errorf("the descriptors cover %d renderings and %d refusals; want both", rendered, refused)
	}
	for _, op := range []string{"increment", "primary_step", "cap", "odds", "grant", "upgrade"} {
		if ops[op] == 0 {
			t.Errorf("the vector file has no %s vector", op)
		}
	}
	if refusals == 0 {
		t.Error("the vector file has no refusal")
	}
}

// TestDesignNumbersAreInTheVectors: the numbers design/33 states are in the shared file as the
// design states them, so the file cannot be refreshed into something the design does not say.
func TestDesignNumbersAreInTheVectors(t *testing.T) {
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var f vectorFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	weights := func(v vector) []int64 {
		var out []int64
		if v.Odds != nil {
			for _, o := range *v.Odds {
				out = append(out, o.Weight)
			}
		}
		return out
	}
	want := map[string]func(v vector) bool{
		"increment: VsPlant step 15, tier 90, Fireball power scale 700 is 9.45, so 9": func(v vector) bool { return *v.Add == 9 },
		"odds: 4 fire feeds power (1600 / 1600 / 400 / 400)": func(v vector) bool {
			return reflect.DeepEqual(weights(v), []int64{1600, 1600, 400, 400})
		},
		"odds: 2 fire + 2 water (1000 / 1000 / 1000 / 400)": func(v vector) bool {
			return reflect.DeepEqual(weights(v), []int64{1000, 1000, 1000, 400})
		},
		"odds: 4 nature feeds growth (400 / 400 / 400 / 1600)": func(v vector) bool {
			return reflect.DeepEqual(weights(v), []int64{400, 400, 400, 1600})
		},
		"cap: a half rounds up (vs Water 150 on Seeds of Sprout at scale 950 is 142.5, so 143)": func(v vector) bool { return *v.Cap == 143 },
	}
	for _, v := range f.Vectors {
		if check, ok := want[v.Name]; ok {
			if !check(v) {
				t.Errorf("%s: the file does not say so", v.Name)
			}
			delete(want, v.Name)
		}
	}
	for name := range want {
		t.Errorf("the vector %q is missing", name)
	}
}
