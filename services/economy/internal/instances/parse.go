package instances

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
)

// groupPattern is what a group label looks like. A group is a word of the instance's own, read
// only here, so it is kept as plain as an attribute name.
var groupPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Parse validates the `instances` block of economy.rules against the declared item attributes and
// the item catalogue. It reports every problem it finds, each naming the field, and returns no
// rules when there is any. An absent block (nil, empty or JSON null) is "no instanced items": nil
// rules and no problem.
//
// items answers, for an item id, whether the catalogue declares it and whether it is stackable.
// It is a function and not rules.Item because the rules package calls this one.
func Parse(raw json.RawMessage, schema *attrs.Schema, items func(id string) (stackable, declared bool)) (*Rules, []string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	var doc document
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, []string{fmt.Sprintf("instances: %v", err)}
	}
	if dec.More() {
		return nil, []string{"instances: trailing data after the JSON object"}
	}
	// encoding/json keeps the last of two members with one name and says nothing. In a document
	// of odds that is a silent change of somebody's chances, so it is refused here.
	if path, found := duplicateMember(trimmed); found {
		return nil, []string{fmt.Sprintf("instances.%s: the member is written twice", path)}
	}
	// encoding/json also matches a member's name whatever its case, so "Unlock_Every" beside
	// "unlock_every" would be a second way to write one member twice, and "Max_Per_Item" alone a
	// spelling no other reader of the document accepts. A name is its documented spelling only.
	var written any
	if err := json.Unmarshal(trimmed, &written); err == nil {
		if path, name, found := misspeltMember(written, reflect.TypeOf(doc), ""); found {
			return nil, []string{fmt.Sprintf("instances.%s: the member is spelt %q; names are matched exactly, case included", path, name)}
		}
	}
	// A material may leave its affinities out. The document every client is served says so with an
	// empty list, never with a null a stricter reader would have to guess at.
	for id, m := range doc.Materials {
		if m.Affinity == nil {
			m.Affinity = []affinityDocument{}
			doc.Materials[id] = m
		}
	}

	p := &parser{doc: doc, schema: schema, items: items}
	r := p.run()
	if len(p.problems) > 0 {
		sort.Strings(p.problems)
		return nil, p.problems
	}
	canonical, err := json.Marshal(doc)
	if err != nil {
		return nil, []string{fmt.Sprintf("instances: %v", err)}
	}
	r.canonical = canonical
	r.kindLimit = p.kindMax
	return r, nil
}

// duplicateMember walks a JSON value and reports the first object member that is written twice,
// as a dotted path.
func duplicateMember(raw []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	type frame struct {
		object bool
		seen   map[string]bool
		key    string // the member being read, for an object
		index  int    // the element being read, for an array
	}
	var stack []*frame
	path := func(last string) string {
		var parts []string
		for _, f := range stack {
			switch {
			case f.object && f.key != "":
				parts = append(parts, f.key)
			case !f.object:
				parts = append(parts, strconv.Itoa(f.index))
			}
		}
		if last != "" {
			parts = append(parts, last)
		}
		return strings.Join(parts, ".")
	}
	// done marks one value of the enclosing container as read.
	done := func() {
		if len(stack) == 0 {
			return
		}
		top := stack[len(stack)-1]
		if top.object {
			top.key = ""
		} else {
			top.index++
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", false
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, &frame{object: true, seen: map[string]bool{}})
			case '[':
				stack = append(stack, &frame{})
			default:
				stack = stack[:len(stack)-1]
				done()
			}
		case string:
			if len(stack) > 0 {
				if top := stack[len(stack)-1]; top.object && top.key == "" {
					if top.seen[t] {
						return path(t), true
					}
					top.seen[t] = true
					top.key = t
					continue
				}
			}
			done()
		default:
			done()
		}
	}
}

// misspeltMember walks a decoded JSON value beside the Go type it was decoded into and reports the
// first object member whose name is not exactly a member the type declares: its dotted path and
// the documented spelling. The decoder has already refused names that match nothing, so what is
// left to find is a name in another case.
func misspeltMember(value any, t reflect.Type, path string) (at, want string, found bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	join := func(key string) string {
		if path == "" {
			return key
		}
		return path + "." + key
	}
	switch v := value.(type) {
	case map[string]any:
		switch t.Kind() {
		case reflect.Struct:
			members := map[string]reflect.Type{}
			for i := 0; i < t.NumField(); i++ {
				name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
				if name != "" && name != "-" {
					members[name] = t.Field(i).Type
				}
			}
			for _, key := range sortedKeys(v) {
				member, exact := members[key]
				if !exact {
					for name := range members {
						if strings.EqualFold(name, key) {
							return join(key), name, true
						}
					}
					return join(key), strings.ToLower(key), true
				}
				if at, want, found := misspeltMember(v[key], member, join(key)); found {
					return at, want, true
				}
			}
		case reflect.Map:
			for _, key := range sortedKeys(v) {
				if at, want, found := misspeltMember(v[key], t.Elem(), join(key)); found {
					return at, want, true
				}
			}
		}
	case []any:
		if t.Kind() == reflect.Slice {
			for i, e := range v {
				if at, want, found := misspeltMember(e, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); found {
					return at, want, true
				}
			}
		}
	}
	return "", "", false
}

type parser struct {
	doc      document
	schema   *attrs.Schema
	items    func(id string) (stackable, declared bool)
	problems []string

	// valueMax is the lowest declared max over every value attribute, and kindMax over every kind
	// attribute: a kind may land in any slot, so it must fit the tightest.
	valueMax, kindMax int64
	groups            map[string]bool
}

func (p *parser) fail(format string, args ...any) {
	p.problems = append(p.problems, "instances."+fmt.Sprintf(format, args...))
}

func (p *parser) run() *Rules {
	doc := p.doc
	r := &Rules{doc: doc, kinds: map[int64]kind{}, materials: map[string]material{}, items: map[string]item{}}

	if doc.MaxPerItem < 1 || doc.MaxPerItem > MaxPerItemLimit {
		p.fail("max_per_item: %d is not 1-%d", doc.MaxPerItem, MaxPerItemLimit)
	}

	fieldsOK := p.checkFields()
	p.checkTiers()
	p.checkUpgrade(fieldsOK)

	// Kinds first: materials and items name them.
	p.groups = map[string]bool{}
	for _, key := range sortedKeys(doc.Kinds) {
		// A group is declared by its kind even when the kind fails another check: one bad kind
		// must not make every scale and affinity of its group look undeclared as well.
		if g := doc.Kinds[key].Group; groupPattern.MatchString(g) {
			p.groups[g] = true
		}
		if k, ok := p.checkKind(key, doc.Kinds[key], fieldsOK); ok {
			r.kinds[k.id] = k
		}
	}
	if len(doc.Kinds) == 0 {
		p.fail("kinds: no kinds are declared")
	}

	if len(doc.Materials) == 0 {
		p.fail("materials: no materials are declared, so no copy could be upgraded")
	}
	if len(doc.Materials) > MaxMaterials {
		p.fail("materials: %d materials are declared; at most %d are allowed", len(doc.Materials), MaxMaterials)
	}
	for _, id := range sortedKeys(doc.Materials) {
		if m, ok := p.checkMaterial(id, doc.Materials[id], r.kinds); ok {
			r.materials[id] = m
		}
	}

	if len(doc.Items) == 0 {
		p.fail("items: no items are declared; omit the instances block instead")
	}
	for _, id := range sortedKeys(doc.Items) {
		if it, ok := p.checkItem(id, doc.Items[id], r.kinds, fieldsOK); ok {
			r.items[id] = it
			r.itemIDs = append(r.itemIDs, id)
		}
	}
	// A roster lists, per player, each instanced item's id and one entry per copy, and holds at
	// most MaxRosterEntries of them. A rule set whose full collection could not fit would have
	// copies left out of every roster of a player who collected them all, so it is refused.
	if n := int64(len(doc.Items)); doc.MaxPerItem >= 1 && n*(doc.MaxPerItem+1) > MaxRosterEntries {
		p.fail("max_per_item: %d instanced items of up to %d copies each is %d roster entries (an id and a descriptor per copy); a roster holds %d per player",
			n, doc.MaxPerItem, n*(doc.MaxPerItem+1), int64(MaxRosterEntries))
	}
	if len(p.problems) == 0 {
		p.checkWeightSums(r)
	}
	return r
}

// checkWeightSums refuses a document under which the weights of one level's roll could add up
// past MaxWeightSum. It works the worst case out in big integers rather than trusting a product
// not to wrap: the largest pot the rules accept, every unit of it the material that pulls a kind
// hardest, and every secondary kind of an item a candidate at once.
func (p *parser) checkWeightSums(r *Rules) {
	totals := r.ValidTotals(0)
	if len(totals) == 0 {
		return
	}
	largest := big.NewInt(totals[len(totals)-1])
	limit := big.NewInt(MaxWeightSum)
	// pull is the most affinity one point of any material gives a kind.
	pull := func(k kind) int64 {
		var most int64
		for _, m := range r.materials {
			most = max(most, m.byGroup[k.group]+m.byKind[k.id])
		}
		return most
	}
	for _, id := range r.itemIDs {
		sum := new(big.Int)
		for _, c := range r.items[id].secondary {
			k := r.kinds[c.Kind]
			w := new(big.Int).Mul(big.NewInt(p.doc.Upgrade.BaseWeight), largest)
			aff := new(big.Int).Mul(big.NewInt(p.doc.Upgrade.AffinityGain), largest)
			w.Add(w, aff.Mul(aff, big.NewInt(pull(k))))
			// An unlock multiplies by the table weight; a raise does not, so at least 1.
			sum.Add(sum, w.Mul(w, big.NewInt(max(1, c.Weight))))
		}
		if sum.Cmp(limit) > 0 {
			p.fail("items.%s: the weights of one level's roll could add up to %s, past %d; lower upgrade.base_weight, upgrade.affinity_gain, the affinities or the item's table weights",
				id, sum.String(), int64(MaxWeightSum))
		}
	}
}

// checkFields validates the attribute names a copy is stored under: each a declared integer
// attribute, none used twice.
func (p *parser) checkFields() bool {
	f := p.doc.Fields
	ok := true
	seen := map[string]string{}
	p.valueMax, p.kindMax = attrs.MaxValue, attrs.MaxValue

	check := func(where, name string) (attrs.Field, bool) {
		if name == "" {
			p.fail("fields.%s: an attribute name is required", where)
			ok = false
			return attrs.Field{}, false
		}
		field, declared := p.schema.Field(name)
		switch {
		case !declared:
			p.fail("fields.%s: %q is not an attribute item_attrs declares", where, name)
		case field.Type != attrs.TypeInteger:
			p.fail("fields.%s: %q is a %s attribute; it must be an integer", where, name, field.Type)
		case field.Lo() > 0:
			p.fail("fields.%s: %q has min %d; it must admit 0, which is what an empty slot stores", where, name, field.Lo())
		case seen[name] != "":
			p.fail("fields.%s: %q is already used by fields.%s", where, name, seen[name])
		default:
			seen[name] = where
			return field, true
		}
		ok = false
		return attrs.Field{}, false
	}

	if level, good := check("level", f.Level); good && (level.Min == nil || *level.Min != 0) {
		// A level counts from 0, and the cost of the next one is worked out from it: a
		// declaration that admitted a negative level would admit a copy no pot could be priced
		// for.
		p.fail("fields.level: %q must declare min 0; a copy's level counts from 0", f.Level)
		ok = false
	}
	if field, good := check("primary.kind", f.Primary.Kind); good {
		p.kindMax = min(p.kindMax, field.Hi())
	}
	if field, good := check("primary.value", f.Primary.Value); good {
		p.valueMax = min(p.valueMax, field.Hi())
	}
	if len(f.Secondary) < 1 || len(f.Secondary) > MaxSecondarySlots {
		p.fail("fields.secondary: %d slots are declared; 1-%d are allowed", len(f.Secondary), MaxSecondarySlots)
		ok = false
	}
	for i, s := range f.Secondary {
		if field, good := check(fmt.Sprintf("secondary[%d].kind", i), s.Kind); good {
			p.kindMax = min(p.kindMax, field.Hi())
		}
		if field, good := check(fmt.Sprintf("secondary[%d].value", i), s.Value); good {
			p.valueMax = min(p.valueMax, field.Hi())
		}
	}
	return ok
}

func (p *parser) checkTiers() {
	t := p.doc.Tiers
	if len(t) < 1 || len(t) > MaxTiers {
		p.fail("tiers: %d tiers are declared; 1-%d are allowed", len(t), MaxTiers)
	}
	for i, v := range t {
		if v < 1 || v > MaxTier {
			p.fail("tiers[%d]: %d is not a percentage of 1-%d", i, v, MaxTier)
		}
	}
}

func (p *parser) checkUpgrade(fieldsOK bool) {
	u := p.doc.Upgrade
	if u.MaxLevel < 1 || u.MaxLevel > MaxLevelLimit {
		p.fail("upgrade.max_level: %d is not 1-%d", u.MaxLevel, MaxLevelLimit)
	} else if fieldsOK {
		if level, ok := p.schema.Field(p.doc.Fields.Level); ok && u.MaxLevel > level.Hi() {
			p.fail("upgrade.max_level: %d is above the max %d of the %q attribute", u.MaxLevel, level.Hi(), level.Name)
		}
	}
	if u.Cost.Base < 1 || u.Cost.Base > MaxCostBase {
		p.fail("upgrade.cost.base: %d is not 1-%d", u.Cost.Base, MaxCostBase)
	}
	if u.Cost.Step < 0 || u.Cost.Step > MaxCostStep {
		p.fail("upgrade.cost.step: %d is not 0-%d", u.Cost.Step, MaxCostStep)
	}
	// A base weight of zero could leave a level with no weight to draw from, and odds of 0/0
	// cannot be disclosed.
	if u.BaseWeight < 1 || u.BaseWeight > MaxBaseWeight {
		p.fail("upgrade.base_weight: %d is not 1-%d", u.BaseWeight, MaxBaseWeight)
	}
	if u.AffinityGain < 0 || u.AffinityGain > MaxAffinityGain {
		p.fail("upgrade.affinity_gain: %d is not 0-%d", u.AffinityGain, MaxAffinityGain)
	}
	if u.UnlockEvery < 0 || u.UnlockEvery > MaxLevelLimit {
		p.fail("upgrade.unlock_every: %d is not 0-%d (0 never unlocks a slot)", u.UnlockEvery, MaxLevelLimit)
	}
}

func (p *parser) checkBand(where string, band []int64, max int64) (lo, hi int64, ok bool) {
	if len(band) != 2 {
		p.fail("%s: a band is [lowest, highest]; this has %d numbers", where, len(band))
		return 0, 0, false
	}
	lo, hi = band[0], band[1]
	// A rolled start is at least 1, so a lowest of 0 would be a value no copy ever starts at.
	if lo < 1 || lo > hi {
		p.fail("%s: [%d, %d] is not a band of 1 <= lowest <= highest", where, lo, hi)
		return 0, 0, false
	}
	if max >= 1 && hi > max {
		p.fail("%s: highest %d is above the kind's max %d", where, hi, max)
		return 0, 0, false
	}
	return lo, hi, true
}

func (p *parser) checkKind(key string, d kindDocument, fieldsOK bool) (kind, bool) {
	where := "kinds." + key
	id, err := strconv.ParseInt(key, 10, 64)
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != key {
		p.fail("%s: a kind is named by a positive integer", where)
		return kind{}, false
	}
	before := len(p.problems)
	if fieldsOK && id > p.kindMax {
		p.fail("%s: %d is above the max %d of the kind attributes", where, id, p.kindMax)
	}
	if !groupPattern.MatchString(d.Group) {
		p.fail("%s.group: %q is not 1-32 characters of [a-z][a-z0-9_]", where, d.Group)
	}
	if d.Max < 1 {
		p.fail("%s.max: %d must be positive", where, d.Max)
	} else if fieldsOK && d.Max > p.valueMax {
		p.fail("%s.max: %d is above the max %d of the value attributes", where, d.Max, p.valueMax)
	}

	k := kind{id: id, group: d.Group, max: d.Max}
	if d.PrimaryStart != nil {
		if lo, hi, ok := p.checkBand(where+".primary_start", d.PrimaryStart, d.Max); ok {
			k.primary, k.primaryLo, k.primaryHi = true, lo, hi
		}
		switch {
		case d.PrimaryStep == nil:
			p.fail("%s.primary_step: required beside primary_start (0 for a primary that does not grow)", where)
		case *d.PrimaryStep < 0 || *d.PrimaryStep > attrs.MaxValue:
			p.fail("%s.primary_step: %d must not be negative", where, *d.PrimaryStep)
		default:
			k.primaryStep = *d.PrimaryStep
		}
	} else if d.PrimaryStep != nil {
		p.fail("%s.primary_step: set without primary_start", where)
	}
	if d.Start != nil {
		if lo, hi, ok := p.checkBand(where+".start", d.Start, d.Max); ok {
			k.secondary, k.lo, k.hi = true, lo, hi
		}
		switch {
		case d.Step == nil:
			p.fail("%s.step: required beside start", where)
		case *d.Step < 1 || *d.Step > attrs.MaxValue:
			p.fail("%s.step: %d must be positive", where, *d.Step)
		default:
			k.step = *d.Step
		}
	} else if d.Step != nil {
		p.fail("%s.step: set without start", where)
	}
	if d.PrimaryStart == nil && d.Start == nil {
		p.fail("%s: declares neither primary_start nor start, so nothing could roll it", where)
	}
	return k, len(p.problems) == before
}

func (p *parser) checkMaterial(id string, d materialDocument, kinds map[int64]kind) (material, bool) {
	where := "materials." + id
	before := len(p.problems)
	switch stackable, declared := p.items(id); {
	case !declared:
		p.fail("%s: is not an item the catalogue declares", where)
	case !stackable:
		p.fail("%s: is not a stackable item; a material is spent by quantity", where)
	}
	if _, instanced := p.doc.Items[id]; instanced {
		p.fail("%s: is itself an instanced item", where)
	}
	if d.Amount < 1 || d.Amount > MaxMaterialAmount {
		p.fail("%s.amount: %d is not 1-%d", where, d.Amount, MaxMaterialAmount)
	}
	m := material{amount: d.Amount, byGroup: map[string]int64{}, byKind: map[int64]int64{}, affinity: d.Affinity}
	for i, a := range d.Affinity {
		at := fmt.Sprintf("%s.affinity[%d]", where, i)
		if a.Weight < 0 || a.Weight > MaxAffinityWeight {
			p.fail("%s.weight: %d is not 0-%d", at, a.Weight, MaxAffinityWeight)
		}
		switch {
		case (a.Group == "") == (a.Kind == 0):
			p.fail("%s: names a group or a kind, exactly one of them", at)
		case a.Group != "":
			if !p.groups[a.Group] {
				p.fail("%s.group: %q is not the group of any declared kind", at, a.Group)
			} else if _, twice := m.byGroup[a.Group]; twice {
				p.fail("%s.group: %q is named twice", at, a.Group)
			} else {
				m.byGroup[a.Group] = a.Weight
			}
		default:
			if _, known := kinds[a.Kind]; !known {
				if _, declared := p.doc.Kinds[strconv.FormatInt(a.Kind, 10)]; !declared {
					p.fail("%s.kind: %d is not a declared kind", at, a.Kind)
				}
			} else if _, twice := m.byKind[a.Kind]; twice {
				p.fail("%s.kind: %d is named twice", at, a.Kind)
			} else {
				m.byKind[a.Kind] = a.Weight
			}
		}
	}
	return m, len(p.problems) == before
}

func (p *parser) checkItem(id string, d itemDocument, kinds map[int64]kind, fieldsOK bool) (item, bool) {
	where := "items." + id
	before := len(p.problems)
	switch stackable, declared := p.items(id); {
	case !declared:
		p.fail("%s: is not an item the catalogue declares", where)
	case stackable:
		p.fail("%s: is stackable; an instanced item is one row per copy, so it must not be", where)
	}

	it := item{id: id, primary: d.Primary, secondary: d.Secondary, counts: d.SecondaryCount, scale: d.Scale, dismantle: d.Dismantle}

	for _, g := range sortedKeys(d.Scale) {
		switch s := d.Scale[g]; {
		case !p.groups[g]:
			p.fail("%s.scale.%s: is not the group of any declared kind", where, g)
		case s < 1 || s > MaxScale:
			p.fail("%s.scale.%s: %d is not 1-%d (per mille)", where, g, s, MaxScale)
		}
	}

	// known resolves a kind an item names. A kind the document declares but that failed its own
	// checks is not reported again here.
	known := func(at string, id int64) (kind, bool) {
		if k, ok := kinds[id]; ok {
			return k, true
		}
		if _, declared := p.doc.Kinds[strconv.FormatInt(id, 10)]; !declared {
			p.fail("%s: kind %d is not declared under instances.kinds", at, id)
		}
		return kind{}, false
	}
	fits := func(at string, k kind) {
		if !fieldsOK {
			return
		}
		switch limit := roundHalfUp(k.max*it.scaleOf(k), 1000); {
		case limit < 1:
			p.fail("%s: kind %d could never hold a value: its max %d scaled by %d per mille is below 1", at, k.id, k.max, it.scaleOf(k))
		case limit > p.valueMax:
			p.fail("%s: kind %d scaled by %d per mille reaches %d, above the max %d of the value attributes", at, k.id, it.scaleOf(k), limit, p.valueMax)
		}
	}

	if len(d.Primary) < 1 || len(d.Primary) > MaxPrimaryKinds {
		p.fail("%s.primary: %d kinds are listed; 1-%d are allowed", where, len(d.Primary), MaxPrimaryKinds)
	}
	seen := map[int64]bool{}
	var total int64
	for i, e := range d.Primary {
		at := fmt.Sprintf("%s.primary[%d]", where, i)
		if e.Weight < 0 || e.Weight > MaxTableWeight {
			p.fail("%s.weight: %d is not 0-%d", at, e.Weight, MaxTableWeight)
		}
		if seen[e.Kind] {
			p.fail("%s: kind %d is listed twice", at, e.Kind)
			continue
		}
		seen[e.Kind] = true
		total += e.Weight
		if k, ok := known(at, e.Kind); ok {
			if !k.primary {
				p.fail("%s: kind %d declares no primary_start, so it cannot be a primary", at, e.Kind)
			} else {
				fits(at, k)
			}
		}
	}
	if len(d.Primary) > 0 && total < 1 {
		p.fail("%s.primary: the weights sum to 0, so nothing could be drawn", where)
	}

	if len(d.Secondary) > MaxSecondaryKinds {
		p.fail("%s.secondary: %d kinds are listed; at most %d are allowed", where, len(d.Secondary), MaxSecondaryKinds)
	}
	seen = map[int64]bool{}
	weighted := 0
	for i, e := range d.Secondary {
		at := fmt.Sprintf("%s.secondary[%d]", where, i)
		if e.Weight < 0 || e.Weight > MaxTableWeight {
			p.fail("%s.weight: %d is not 0-%d", at, e.Weight, MaxTableWeight)
		}
		if seen[e.Kind] {
			p.fail("%s: kind %d is listed twice", at, e.Kind)
			continue
		}
		seen[e.Kind] = true
		if e.Weight > 0 {
			weighted++
		}
		if k, ok := known(at, e.Kind); ok {
			if !k.secondary {
				p.fail("%s: kind %d declares no start, so it cannot be a secondary", at, e.Kind)
			} else {
				fits(at, k)
			}
		}
	}
	// A copy may carry every slot's kind plus its primary, and a kind is never on a copy twice,
	// so one more weighted kind than there are slots is what keeps every slot fillable.
	if slots := len(p.doc.Fields.Secondary); fieldsOK && weighted < slots+1 {
		p.fail("%s.secondary: %d kinds have a weight above 0; at least %d are needed (the %d slots plus one, because the primary's kind is never repeated)",
			where, weighted, slots+1, slots)
	}

	if len(d.SecondaryCount) < 1 || len(d.SecondaryCount) > MaxSecondarySlots+1 {
		p.fail("%s.secondary_count: %d counts are listed; 1-%d are allowed", where, len(d.SecondaryCount), MaxSecondarySlots+1)
	}
	seenCount := map[int]bool{}
	total = 0
	for i, c := range d.SecondaryCount {
		at := fmt.Sprintf("%s.secondary_count[%d]", where, i)
		if c.Weight < 0 || c.Weight > MaxTableWeight {
			p.fail("%s.weight: %d is not 0-%d", at, c.Weight, MaxTableWeight)
		}
		if c.Count < 0 || (fieldsOK && c.Count > len(p.doc.Fields.Secondary)) {
			p.fail("%s.count: %d is not 0-%d, the number of secondary slots", at, c.Count, len(p.doc.Fields.Secondary))
		}
		if seenCount[c.Count] {
			p.fail("%s.count: %d is listed twice", at, c.Count)
			continue
		}
		seenCount[c.Count] = true
		total += c.Weight
	}
	if len(d.SecondaryCount) > 0 && total < 1 {
		p.fail("%s.secondary_count: the weights sum to 0, so nothing could be drawn", where)
	}

	if len(d.Dismantle) > MaxDismantleGrants {
		p.fail("%s.dismantle: %d grants are listed; at most %d are allowed", where, len(d.Dismantle), MaxDismantleGrants)
	}
	seenItem := map[string]bool{}
	for i, g := range d.Dismantle {
		at := fmt.Sprintf("%s.dismantle[%d]", where, i)
		switch stackable, declared := p.items(g.Item); {
		case !declared:
			p.fail("%s.item: %q is not an item the catalogue declares", at, g.Item)
		case !stackable:
			p.fail("%s.item: %q is not stackable; dismantling gives back quantities", at, g.Item)
		case seenItem[g.Item]:
			p.fail("%s.item: %q is listed twice", at, g.Item)
		}
		seenItem[g.Item] = true
		if g.Amount < 1 || g.Amount > MaxDismantleAmount {
			p.fail("%s.amount: %d is not 1-%d", at, g.Amount, int64(MaxDismantleAmount))
		}
	}

	// The descriptor a roster carries has a length limit; a copy that could not fit would be
	// dropped from every roster, so the item is refused here instead.
	if fieldsOK {
		if longest := p.longestDescriptor(id); longest > MaxDescriptorLength {
			p.fail("%s: a copy's roster descriptor could reach %d characters; the limit is %d (shorten the item id or lower the attribute maxima)",
				where, longest, MaxDescriptorLength)
		}
	}
	return it, len(p.problems) == before
}

// longestDescriptor is the most characters Descriptor could produce for an item, from the declared
// maxima of the attributes it prints.
func (p *parser) longestDescriptor(itemID string) int {
	f := p.doc.Fields
	names := []string{f.Level, f.Primary.Kind, f.Primary.Value}
	for _, s := range f.Secondary {
		names = append(names, s.Kind, s.Value)
	}
	n := len(itemID) + 1 + UniqueRefLength + 1 + len(names) - 1
	for _, name := range names {
		field, _ := p.schema.Field(name)
		n += len(strconv.FormatInt(field.Hi(), 10))
	}
	return n
}
