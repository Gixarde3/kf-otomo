// Package instances is the rule set of instanced items: possessions a player may hold several
// copies of, each one its own inventory row with rolled attributes (design/33).
//
// An ordinary possession is one row per player and item. An instanced item is one row per
// *copy*, told apart by inventory_item.unique_ref, and every copy carries numbers the economy
// rolled when it was granted: a level, one primary kind with a value, and a few secondary kinds
// with theirs. A player raises a copy's level by spending declared materials; each level raises
// the primary by a fixed step and one secondary by chance, and what the pot holds moves that
// chance.
//
// # No game word
//
// A kind is a number and a group is a label. What kind 31 means, and why a material favours the
// group "power", is the game's business: this package reads weights, bands and steps from the
// `instances` block of economy.rules and does integer arithmetic on them.
//
// # Pure, and driven by an injected draw
//
// Nothing here touches a database or a random source. Grant and Upgrade take a Draw, a function
// returning a uniform integer in [0, n), and call it in a fixed order. The store passes
// crypto/rand; a test passes a recorded sequence. The SDK carries a C# port of this file for the
// offline fake and for previews, and both read testdata/instance_vectors.json, so the two cannot
// drift: a vector pins the n of every draw as well as the result.
//
// # The draw order
//
// Grant:
//
//  1. the primary kind, weighted over the item's `primary` list in document order;
//  2. the primary's start value, lo + draw(hi − lo + 1), then scaled (at least 1, at most the cap);
//  3. the number of secondary slots to fill, weighted over `secondary_count`;
//  4. for each such slot in order: its kind, weighted over the item's `secondary` list without
//     the kinds already on the copy, then its start value as in 2.
//
// Upgrade, once per level gained:
//
//  1. the primary rises by its scaled step (no draw);
//  2. on an unlock level with an empty slot: the new kind (one draw), then its start (one draw);
//     otherwise: the slot that rises (one draw), then the tier of the rise (one draw). When no
//     secondary can rise, nothing is drawn.
//
// A weighted draw asks for draw(total weight) and walks the candidates in order, subtracting
// weights, exactly as a gacha pool's pick does. Every pick draws, even when only one candidate
// could win, and a start draws even when its band is one number wide: the number of draws never
// depends on the weights.
//
// # Rounding
//
// One rule: every scaled number is a × b / c rounded to the nearest integer, halves up. That is a
// start (v × scale / 1000), a cap (max × scale / 1000), the primary's step (primary_step × scale
// / 1000) and a rise (step × tier × scale / 100000). A start and a rise are never below 1.
package instances

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
)

// Draw returns a uniform integer in [0, n). It is only ever called with n >= 1.
type Draw func(n int64) int64

// The refusals. They are sentinels so the store and the API can map them without parsing text.
var (
	// ErrNotInstanced: the item is not declared under instances.items.
	ErrNotInstanced = errors.New("item is not instanced")
	// ErrMaterialUnknown: a pot names an item that is not a declared material.
	ErrMaterialUnknown = errors.New("unknown material")
	// ErrInvalidPot: a pot that is not a pot: a negative amount, or more legs or a larger number
	// than any pot could hold. An empty pot is not one of these: its total is 0, which is simply
	// not the cost of any level.
	ErrInvalidPot = errors.New("invalid pot")
	// ErrMaxLevel: the copy is at max_level, or the pot would carry it past.
	ErrMaxLevel = errors.New("instance is at its maximum level")
	// ErrInvalidLevel: the copy's stored level is not a level at all, below 0 or above max_level.
	// Nothing can be bought for such a copy. It is also an ErrMaxLevel, so a caller that only
	// asks "can this copy be upgraded" gets one answer, and the route answers one code.
	ErrInvalidLevel error = invalidLevelError{}
	// ErrPotNotExact: the pot's total is not the cost of a whole number of levels. The error
	// returned is a *PotError carrying the totals that are.
	ErrPotNotExact = errors.New("the pot is not the exact cost of a whole number of levels")
	// ErrDraw: the random source answered outside [0, n). Nothing is rolled from a broken source.
	ErrDraw = errors.New("the random source failed; refusing to roll")
)

// invalidLevelError is ErrInvalidLevel's type, so errors.Is(err, ErrMaxLevel) holds for it too.
type invalidLevelError struct{}

func (invalidLevelError) Error() string        { return "instance has a stored level outside its range" }
func (invalidLevelError) Is(target error) bool { return target == ErrMaxLevel }

// PotError is ErrPotNotExact with the totals that would have been accepted, smallest first.
type PotError struct {
	Total       int64
	ValidTotals []int64
}

func (e *PotError) Error() string {
	return fmt.Sprintf("%s: the pot holds %d; valid totals are %v", ErrPotNotExact.Error(), e.Total, e.ValidTotals)
}

// Is makes errors.Is(err, ErrPotNotExact) hold.
func (e *PotError) Is(target error) bool { return target == ErrPotNotExact }

// Material is one leg of a pot: how many of one declared material.
type Material struct {
	Item   string `json:"item"`
	Amount int64  `json:"amount"`
}

// Grant is one line of what dismantling a copy gives back.
type Grant struct {
	Item   string `json:"item"`
	Amount int64  `json:"amount"`
}

// SlotWeight is one candidate of a level-up's secondary roll and its weight. For a raise, Slot is
// the 1-based secondary slot; for an unlock it is 0 (omitted), because the kind has no slot yet.
// The chance of a candidate is its weight over the sum of the list.
type SlotWeight struct {
	Slot   int   `json:"slot,omitempty"`
	Kind   int64 `json:"kind"`
	Weight int64 `json:"weight"`
}

// PrimaryGain is what one level did to the primary: Add is what was actually added (less than the
// step once the kind's cap is reached), Value what it holds afterwards.
type PrimaryGain struct {
	Kind  int64 `json:"kind"`
	Add   int64 `json:"add"`
	Value int64 `json:"value"`
}

// Rolled is the secondary a level-up landed on. Unlock marks a new kind in an empty slot, where
// Add equals Value; otherwise Tier is the percentage of the step the rise got.
type Rolled struct {
	Slot   int   `json:"slot"`
	Unlock bool  `json:"unlock,omitempty"`
	Kind   int64 `json:"kind"`
	Tier   int64 `json:"tier,omitempty"`
	Add    int64 `json:"add"`
	Value  int64 `json:"value"`
}

// Step is one level gained: the level reached, the primary's gain, the weights the secondary roll
// used, and what it landed on. Rolled is nil when no secondary could rise (every one at its cap).
type Step struct {
	Level   int64        `json:"level"`
	Primary PrimaryGain  `json:"primary"`
	Odds    []SlotWeight `json:"odds"`
	Rolled  *Rolled      `json:"rolled,omitempty"`
}

// pair names the two attributes of one stat: which kind it is, and its value.
type pair struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

type fieldsDocument struct {
	Level     string `json:"level"`
	Primary   pair   `json:"primary"`
	Secondary []pair `json:"secondary"`
}

type kindDocument struct {
	Group        string  `json:"group"`
	PrimaryStart []int64 `json:"primary_start,omitempty"`
	PrimaryStep  *int64  `json:"primary_step,omitempty"`
	Start        []int64 `json:"start,omitempty"`
	Step         *int64  `json:"step,omitempty"`
	Max          int64   `json:"max"`
}

type affinityDocument struct {
	Group  string `json:"group,omitempty"`
	Kind   int64  `json:"kind,omitempty"`
	Weight int64  `json:"weight"`
}

type materialDocument struct {
	Amount   int64              `json:"amount"`
	Affinity []affinityDocument `json:"affinity"`
}

type costDocument struct {
	Base int64 `json:"base"`
	Step int64 `json:"step"`
}

type upgradeDocument struct {
	MaxLevel     int64        `json:"max_level"`
	Cost         costDocument `json:"cost"`
	BaseWeight   int64        `json:"base_weight"`
	AffinityGain int64        `json:"affinity_gain"`
	UnlockEvery  int64        `json:"unlock_every"`
}

type kindWeight struct {
	Kind   int64 `json:"kind"`
	Weight int64 `json:"weight"`
}

type countWeight struct {
	Count  int   `json:"count"`
	Weight int64 `json:"weight"`
}

type itemDocument struct {
	Primary        []kindWeight     `json:"primary"`
	Secondary      []kindWeight     `json:"secondary"`
	SecondaryCount []countWeight    `json:"secondary_count"`
	Scale          map[string]int64 `json:"scale,omitempty"`
	Dismantle      []Grant          `json:"dismantle,omitempty"`
}

// document is the `instances` block of economy.rules.
type document struct {
	MaxPerItem int64                       `json:"max_per_item"`
	Fields     fieldsDocument              `json:"fields"`
	Tiers      []int64                     `json:"tiers"`
	Kinds      map[string]kindDocument     `json:"kinds"`
	Materials  map[string]materialDocument `json:"materials"`
	Upgrade    upgradeDocument             `json:"upgrade"`
	Items      map[string]itemDocument     `json:"items"`
}

// kind is one declared kind, compiled.
type kind struct {
	id                   int64
	group                string
	primary              bool
	primaryLo, primaryHi int64
	primaryStep          int64
	secondary            bool
	lo, hi               int64
	step                 int64
	max                  int64
}

type material struct {
	amount   int64
	byGroup  map[string]int64
	byKind   map[int64]int64
	affinity []affinityDocument
}

type item struct {
	id        string
	primary   []kindWeight
	secondary []kindWeight
	counts    []countWeight
	scale     map[string]int64
	dismantle []Grant
}

// Rules is the validated `instances` block. Read-only after Parse and safe for concurrent use.
// A nil *Rules is a deployment that declares no instanced item: every item is plain.
type Rules struct {
	doc       document
	canonical json.RawMessage
	kinds     map[int64]kind
	materials map[string]material
	items     map[string]item
	itemIDs   []string
	// kindLimit is the highest number the kind attributes may hold; a stored kind above it is
	// not a kind.
	kindLimit int64
}

// KindLimit is the highest number a stored kind may be: the lowest max of the kind attributes.
func (r *Rules) KindLimit() int64 {
	if r == nil {
		return 0
	}
	return r.kindLimit
}

// Limits a document must fit inside. They bound the arithmetic, not a game: with them the sum of
// an unlock's weights stays far inside an int64.
const (
	MaxPerItemLimit    = 1000
	MaxSecondarySlots  = 6
	MaxTiers           = 16
	MaxTier            = 1000
	MaxLevelLimit      = 100
	MaxCostBase        = 1000
	MaxCostStep        = 100
	MaxBaseWeight      = 10000
	MaxAffinityGain    = 1000
	MaxAffinityWeight  = 1000
	MaxMaterialAmount  = 1000
	MaxMaterials       = 32
	MaxTableWeight     = 10000
	MaxPrimaryKinds    = 16
	MaxSecondaryKinds  = 64
	MaxScale           = 10000
	MaxDismantleGrants = 16
	MaxDismantleAmount = 100000
	MaxPotLegs         = 16
	MaxPotAmount       = 1_000_000_000
	// MaxWeightSum is the most the weights of one level's roll may add up to, under any pot the
	// rules accept. The weights are disclosed and travel as JSON numbers, so they are kept inside
	// what a signed 32-bit integer holds: a client that reads them into an int never overflows.
	MaxWeightSum        = 1<<31 - 1
	MaxDescriptorLength = 128
	// MaxRosterEntries is how many entries a signed roster holds per player (the Allocator's
	// limit): a full collection of every instanced item must fit it.
	MaxRosterEntries     = 128
	UniqueRefLength      = 12
	defaultScalePermille = 1000
)

// Instanced reports whether item is declared under instances.items.
func (r *Rules) Instanced(itemID string) bool {
	if r == nil {
		return false
	}
	_, ok := r.items[itemID]
	return ok
}

// Items lists the instanced item ids, sorted.
func (r *Rules) Items() []string {
	if r == nil {
		return nil
	}
	return append([]string(nil), r.itemIDs...)
}

// MaxPerItem is how many copies of one instanced item a player may hold.
func (r *Rules) MaxPerItem() int64 {
	if r == nil {
		return 0
	}
	return r.doc.MaxPerItem
}

// MaxLevel is the level no copy passes.
func (r *Rules) MaxLevel() int64 {
	if r == nil {
		return 0
	}
	return r.doc.Upgrade.MaxLevel
}

// Document is the block as this service reads it, for the player route that discloses it. It is
// the parsed document re-encoded, so two releases with the same rules answer the same bytes.
func (r *Rules) Document() json.RawMessage {
	if r == nil {
		return json.RawMessage("null")
	}
	return r.canonical
}

// Dismantle is what dismantling one copy of item grants. Nil for an item that grants nothing.
func (r *Rules) Dismantle(itemID string) []Grant {
	if r == nil {
		return nil
	}
	return append([]Grant(nil), r.items[itemID].dismantle...)
}

// FieldNames lists the attribute names a copy carries, in descriptor order: level, the primary's
// kind and value, then each secondary slot's kind and value.
func (r *Rules) FieldNames() []string {
	if r == nil {
		return nil
	}
	f := r.doc.Fields
	out := []string{f.Level, f.Primary.Kind, f.Primary.Value}
	for _, s := range f.Secondary {
		out = append(out, s.Kind, s.Value)
	}
	return out
}

// Level reads a copy's level.
func (r *Rules) Level(a attrs.Attrs) int64 {
	if r == nil {
		return 0
	}
	return a.Int(r.doc.Fields.Level)
}

// Descriptor renders one copy as a single string a roster can carry:
//
//	<item_id>:<unique_ref>:<level>.<primary_kind>.<primary_value>.<s1_kind>.<s1_value>…
//
// A reader parses it from the right: item ids may themselves contain ':'.
func (r *Rules) Descriptor(itemID, uniqueRef string, a attrs.Attrs) string {
	names := r.FieldNames()
	buf := make([]byte, 0, len(itemID)+len(uniqueRef)+2+4*len(names))
	buf = append(buf, itemID...)
	buf = append(buf, ':')
	buf = append(buf, uniqueRef...)
	buf = append(buf, ':')
	for i, n := range names {
		if i > 0 {
			buf = append(buf, '.')
		}
		buf = strconv.AppendInt(buf, a.Int(n), 10)
	}
	return string(buf)
}

// ParseDescriptor reads a descriptor back into the item id, the copy's ref and its attributes. It
// is parsed from the right, because an item id may contain ':'. The last part must be exactly as
// many numbers as a copy has attributes, each written in digits alone; the part before it a ref
// (1 to 32 characters of [0-9a-z]); what is left, the item id, must not be empty. Anything else is
// not a descriptor: an item id, the "OMITTED:<n>" marker, a descriptor of other rules.
func (r *Rules) ParseDescriptor(text string) (itemID, uniqueRef string, a attrs.Attrs, ok bool) {
	names := r.FieldNames()
	last := strings.LastIndexByte(text, ':')
	if len(names) == 0 || last <= 0 {
		return "", "", nil, false
	}
	mid := strings.LastIndexByte(text[:last], ':')
	if mid <= 0 {
		return "", "", nil, false
	}
	itemID, uniqueRef = text[:mid], text[mid+1:last]
	if len(uniqueRef) == 0 || len(uniqueRef) > 32 {
		return "", "", nil, false
	}
	for _, c := range uniqueRef {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') {
			return "", "", nil, false
		}
	}
	numbers := strings.Split(text[last+1:], ".")
	if len(numbers) != len(names) {
		return "", "", nil, false
	}
	a = make(attrs.Attrs, len(names))
	for i, n := range numbers {
		if n == "" || len(n) > 18 {
			return "", "", nil, false
		}
		for _, c := range n {
			if c < '0' || c > '9' {
				return "", "", nil, false
			}
		}
		v, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			return "", "", nil, false
		}
		a[names[i]] = strconv.AppendInt(nil, v, 10)
	}
	return itemID, uniqueRef, a, true
}

// ValidTotals lists the pot totals a copy at level may be upgraded with: the cost of one more
// level, of two, and so on up to max_level. Empty at max_level, and for a level that is not one
// (below 0 or above max_level).
func (r *Rules) ValidTotals(level int64) []int64 {
	if r == nil || level < 0 {
		return nil
	}
	var out []int64
	var sum int64
	for l := level; l < r.doc.Upgrade.MaxLevel; l++ {
		sum += r.doc.Upgrade.Cost.Base + r.doc.Upgrade.Cost.Step*l
		out = append(out, sum)
	}
	return out
}

// Pot reads a pot as the rules count it: legs naming one material are added together, a leg of
// zero is not in the pot at all, and what is left is returned in item-id order. It refuses, in
// this order whatever order the legs come in: a pot with more legs or a larger amount than any
// pot could hold, or any leg with a negative amount, which is never netted against another
// (ErrInvalidPot); then anything in the pot that is not a declared material (ErrMaterialUnknown).
// Whether the total buys anything is the copy's question, answered by Upgrade.
func (r *Rules) Pot(pot []Material) ([]Material, error) {
	legs, _, err := r.readPot(pot)
	return legs, err
}

// pot is a validated pot: its total in material points and the weight formula's inputs.
type potState struct {
	total   int64
	byGroup map[string]int64 // Σ points × affinity, per group
	byKind  map[int64]int64  // Σ points × affinity, per single kind
}

func (r *Rules) readPot(pot []Material) ([]Material, potState, error) {
	p := potState{byGroup: map[string]int64{}, byKind: map[int64]int64{}}
	if r == nil {
		return nil, p, ErrNotInstanced
	}
	if len(pot) > MaxPotLegs {
		return nil, p, fmt.Errorf("%w: at most %d materials per call", ErrInvalidPot, MaxPotLegs)
	}
	// A negative amount is refused before anything else, and is not netted against another leg
	// of the same material: 5 and -1 is a malformed pot, not a pot of 4.
	for _, leg := range pot {
		if leg.Amount < 0 || leg.Amount > MaxPotAmount {
			return nil, p, fmt.Errorf("%w: %q has amount %d; it must be 0-%d", ErrInvalidPot, leg.Item, leg.Amount, int64(MaxPotAmount))
		}
	}
	// Legs of one material are one quantity.
	sums := map[string]int64{}
	var order []string
	for _, leg := range pot {
		if _, seen := sums[leg.Item]; !seen {
			order = append(order, leg.Item)
		}
		sums[leg.Item] += leg.Amount
	}
	sort.Strings(order)
	legs := make([]Material, 0, len(order))
	for _, id := range order {
		q := sums[id]
		if q == 0 {
			continue // nothing of it is in the pot, whatever it is
		}
		m, ok := r.materials[id]
		if !ok {
			return nil, p, fmt.Errorf("%w: %q", ErrMaterialUnknown, id)
		}
		legs = append(legs, Material{Item: id, Amount: q})
		points := q * m.amount
		p.total += points
		for g, w := range m.byGroup {
			p.byGroup[g] += points * w
		}
		for k, w := range m.byKind {
			p.byKind[k] += points * w
		}
	}
	return legs, p, nil
}

// weight is the formula of design/33 §4:
//
//	w(k) = base_weight × T + affinity_gain × Σ_m points_m × affinity_m(k)
func (r *Rules) weight(p potState, k kind) int64 {
	return r.doc.Upgrade.BaseWeight*p.total + r.doc.Upgrade.AffinityGain*(p.byGroup[k.group]+p.byKind[k.id])
}

// levels is how many levels a pot of total buys a copy at level. An empty pot has a total of 0,
// which buys none and is refused like any other total that is not exact.
func (r *Rules) levels(level, total int64) (int, error) {
	if level < 0 || level > r.doc.Upgrade.MaxLevel {
		// Not a state the service writes: the level attribute's declared range is 0 to at most
		// max_level. A copy that holds one is refused before anything is indexed by its level.
		return 0, fmt.Errorf("%w: level %d is not 0-%d", ErrInvalidLevel, level, r.doc.Upgrade.MaxLevel)
	}
	if level >= r.doc.Upgrade.MaxLevel {
		return 0, fmt.Errorf("%w: level %d of %d", ErrMaxLevel, level, r.doc.Upgrade.MaxLevel)
	}
	valid := r.ValidTotals(level)
	for i, v := range valid {
		if v == total {
			return i + 1, nil
		}
	}
	if total > valid[len(valid)-1] {
		return 0, fmt.Errorf("%w: the pot holds %d and %d reaches level %d", ErrMaxLevel, total, valid[len(valid)-1], r.doc.Upgrade.MaxLevel)
	}
	return 0, &PotError{Total: total, ValidTotals: valid}
}

// roundHalfUp is a/b rounded to the nearest integer, halves up, for non-negative a and positive b.
// It is the only rounding in this package: every scaled number goes through it.
func roundHalfUp(a, b int64) int64 {
	if a <= 0 {
		return 0
	}
	return (2*a + b) / (2 * b)
}

// Increment is what a secondary gains from one rise: step × tier (a percentage) × scale (per
// mille), rounded half up and never below 1. Step 15 at tier 90 under scale 700 is 9.45, so 9.
func Increment(step, tier, scale int64) int64 {
	return max(1, roundHalfUp(step*tier*scale, 100000))
}

// scaleOf is the item's per-mille scale for a kind's group; 1000 when the item declares none.
func (it item) scaleOf(k kind) int64 {
	if s, ok := it.scale[k.group]; ok {
		return s
	}
	return defaultScalePermille
}

// capOf is the most a kind may hold on a copy of this item: max × scale / 1000, rounded half up
// like everything else (150 under scale 950 is 142.5, so 143).
func (it item) capOf(k kind) int64 { return max(1, roundHalfUp(k.max*it.scaleOf(k), 1000)) }

// startOf scales a drawn start value: at least 1, so a kind on a copy always holds something, and
// at most the cap.
func (it item) startOf(k kind, raw int64) int64 {
	return min(max(1, roundHalfUp(raw*it.scaleOf(k), 1000)), it.capOf(k))
}

// primaryStepOf is the scaled amount the primary gains per level.
func (it item) primaryStepOf(k kind) int64 { return roundHalfUp(k.primaryStep*it.scaleOf(k), 1000) }

// incrementOf is what a secondary gains from one rise at tier (a percentage): at least 1.
func (it item) incrementOf(k kind, tier int64) int64 { return Increment(k.step, tier, it.scaleOf(k)) }

// Cap is the most kindID may hold on a copy of itemID, and whether both are declared.
func (r *Rules) Cap(itemID string, kindID int64) (int64, bool) {
	if !r.Instanced(itemID) {
		return 0, false
	}
	k, ok := r.kinds[kindID]
	if !ok {
		return 0, false
	}
	return r.items[itemID].capOf(k), true
}

// PrimaryStep is what a primary of kindID gains per level on a copy of itemID, before its cap,
// and whether both are declared and the kind can be a primary.
func (r *Rules) PrimaryStep(itemID string, kindID int64) (int64, bool) {
	if !r.Instanced(itemID) {
		return 0, false
	}
	k, ok := r.kinds[kindID]
	if !ok || !k.primary {
		return 0, false
	}
	return r.items[itemID].primaryStepOf(k), true
}

// state is a copy's instance attributes, decoded.
type state struct {
	level       int64
	primaryKind int64
	primaryVal  int64
	kinds       []int64
	vals        []int64
}

// read decodes a copy. A stat whose stored kind is not a kind at all (below 1, or above what the
// kind attributes may hold) reads as empty: kind 0 and value 0. A kind inside that range that the
// rules do not declare is kept: it stays on the copy, counts as on it, and never rises.
func (r *Rules) read(a attrs.Attrs) state {
	f := r.doc.Fields
	stat := func(p pair) (int64, int64) {
		k := a.Int(p.Kind)
		if k < 1 || k > r.kindLimit {
			return 0, 0
		}
		return k, a.Int(p.Value)
	}
	s := state{
		level: a.Int(f.Level),
		kinds: make([]int64, len(f.Secondary)),
		vals:  make([]int64, len(f.Secondary)),
	}
	s.primaryKind, s.primaryVal = stat(f.Primary)
	for i, p := range f.Secondary {
		s.kinds[i], s.vals[i] = stat(p)
	}
	return s
}

// write returns base with the instance attributes of s set; every other key is carried over.
func (r *Rules) write(base attrs.Attrs, s state) attrs.Attrs {
	out := make(attrs.Attrs, len(base)+3+2*len(s.kinds))
	for k, v := range base {
		out[k] = v
	}
	set := func(name string, v int64) { out[name] = strconv.AppendInt(nil, v, 10) }
	f := r.doc.Fields
	set(f.Level, s.level)
	set(f.Primary.Kind, s.primaryKind)
	set(f.Primary.Value, s.primaryVal)
	for i, p := range f.Secondary {
		set(p.Kind, s.kinds[i])
		set(p.Value, s.vals[i])
	}
	return out
}

// has reports whether the copy already carries kind, as its primary or in a slot.
func (s state) has(kindID int64) bool {
	if s.primaryKind == kindID {
		return true
	}
	for _, k := range s.kinds {
		if k == kindID {
			return true
		}
	}
	return false
}

func (s state) emptySlot() int {
	for i, k := range s.kinds {
		if k == 0 {
			return i
		}
	}
	return -1
}

// drawer wraps a Draw so a broken source is one error rather than an index out of range.
type drawer struct {
	draw Draw
	err  error
}

func (d *drawer) n(n int64) int64 {
	if d.err != nil {
		return 0
	}
	if n < 1 || d.draw == nil {
		d.err = ErrDraw
		return 0
	}
	v := d.draw(n)
	if v < 0 || v >= n {
		d.err = ErrDraw
		return 0
	}
	return v
}

// pick is a weighted draw over weights whose sum is total: the index it lands on.
func (d *drawer) pick(weights []int64, total int64) int {
	idx := d.n(total)
	for i, w := range weights {
		if idx < w {
			return i
		}
		idx -= w
	}
	return len(weights) - 1
}

// Grant rolls a fresh copy of item: level 0, one primary and the secondaries the count draw
// gives. It returns every instance attribute, empty slots included as 0, so a reader never has to
// tell "not set" from "empty".
func (r *Rules) Grant(itemID string, draw Draw) (attrs.Attrs, error) {
	if !r.Instanced(itemID) {
		return nil, fmt.Errorf("%w: %q", ErrNotInstanced, itemID)
	}
	it := r.items[itemID]
	d := &drawer{draw: draw}
	slots := len(r.doc.Fields.Secondary)
	s := state{kinds: make([]int64, slots), vals: make([]int64, slots)}

	weights := make([]int64, len(it.primary))
	var total int64
	for i, p := range it.primary {
		weights[i] = p.Weight
		total += p.Weight
	}
	pk := r.kinds[it.primary[d.pick(weights, total)].Kind]
	s.primaryKind = pk.id
	s.primaryVal = it.startOf(pk, pk.primaryLo+d.n(pk.primaryHi-pk.primaryLo+1))

	weights = make([]int64, len(it.counts))
	total = 0
	for i, c := range it.counts {
		weights[i] = c.Weight
		total += c.Weight
	}
	count := it.counts[d.pick(weights, total)].Count

	for slot := 0; slot < count && slot < slots; slot++ {
		var candidates []kindWeight
		weights = weights[:0]
		total = 0
		for _, c := range it.secondary {
			if c.Weight > 0 && !s.has(c.Kind) {
				candidates = append(candidates, c)
				weights = append(weights, c.Weight)
				total += c.Weight
			}
		}
		if total == 0 {
			break
		}
		k := r.kinds[candidates[d.pick(weights, total)].Kind]
		s.kinds[slot] = k.id
		s.vals[slot] = it.startOf(k, k.lo+d.n(k.hi-k.lo+1))
	}
	if d.err != nil {
		return nil, d.err
	}
	return r.write(nil, s), nil
}

// candidate is one thing the next level's secondary roll may land on.
type candidate struct {
	slot   int // 0-based; for an unlock, the empty slot every candidate would fill
	kind   kind
	weight int64
}

// next works out the next level's secondary roll for a copy in state s: whether it unlocks a new
// kind or raises one, and the candidates with their weights. It draws nothing.
func (r *Rules) next(it item, s state, p potState) (unlock bool, out []candidate) {
	level := s.level + 1
	if every := r.doc.Upgrade.UnlockEvery; every > 0 && level%every == 0 {
		if slot := s.emptySlot(); slot >= 0 {
			for _, c := range it.secondary {
				k := r.kinds[c.Kind]
				if c.Weight > 0 && !s.has(c.Kind) {
					out = append(out, candidate{slot: slot, kind: k, weight: r.weight(p, k) * c.Weight})
				}
			}
			if len(out) > 0 {
				return true, out
			}
		}
	}
	for i, id := range s.kinds {
		k, ok := r.kinds[id]
		if id == 0 || !ok || !k.secondary || s.vals[i] >= it.capOf(k) {
			continue
		}
		out = append(out, candidate{slot: i, kind: k, weight: r.weight(p, k)})
	}
	return false, out
}

func oddsOf(unlock bool, cands []candidate) []SlotWeight {
	out := make([]SlotWeight, 0, len(cands))
	for _, c := range cands {
		w := SlotWeight{Kind: c.kind.id, Weight: c.weight}
		if !unlock {
			w.Slot = c.slot + 1
		}
		out = append(out, w)
	}
	return out
}

// Odds is the weights the first level of an upgrade would roll its secondary with: exactly the
// list the first Step of Upgrade carries for the same copy and pot. Nil when the upgrade would be
// refused.
func (r *Rules) Odds(itemID string, cur attrs.Attrs, pot []Material) []SlotWeight {
	if !r.Instanced(itemID) {
		return nil
	}
	_, p, err := r.readPot(pot)
	if err != nil {
		return nil
	}
	s := r.read(cur)
	if _, err := r.levels(s.level, p.total); err != nil {
		return nil
	}
	unlock, cands := r.next(r.items[itemID], s, p)
	return oddsOf(unlock, cands)
}

// Upgrade spends pot on a copy: as many levels as the pot's total buys exactly. It returns the
// copy's attributes afterwards and one Step per level. It refuses, changing nothing, with
// ErrNotInstanced, ErrMaterialUnknown, ErrInvalidPot, ErrMaxLevel or a *PotError.
func (r *Rules) Upgrade(itemID string, cur attrs.Attrs, pot []Material, draw Draw) (attrs.Attrs, []Step, error) {
	if !r.Instanced(itemID) {
		return nil, nil, fmt.Errorf("%w: %q", ErrNotInstanced, itemID)
	}
	it := r.items[itemID]
	_, p, err := r.readPot(pot)
	if err != nil {
		return nil, nil, err
	}
	s := r.read(cur)
	n, err := r.levels(s.level, p.total)
	if err != nil {
		return nil, nil, err
	}

	d := &drawer{draw: draw}
	steps := make([]Step, 0, n)
	for i := 0; i < n; i++ {
		step := Step{Level: s.level + 1, Primary: PrimaryGain{Kind: s.primaryKind, Value: s.primaryVal}}
		if pk, ok := r.kinds[s.primaryKind]; ok && pk.primary {
			raised := min(s.primaryVal+it.primaryStepOf(pk), it.capOf(pk))
			if raised > s.primaryVal {
				step.Primary.Add = raised - s.primaryVal
				s.primaryVal = raised
				step.Primary.Value = raised
			}
		}

		unlock, cands := r.next(it, s, p)
		step.Odds = oddsOf(unlock, cands)
		if len(cands) > 0 {
			weights := make([]int64, len(cands))
			var total int64
			for j, c := range cands {
				weights[j] = c.weight
				total += c.weight
			}
			c := cands[d.pick(weights, total)]
			if unlock {
				v := it.startOf(c.kind, c.kind.lo+d.n(c.kind.hi-c.kind.lo+1))
				s.kinds[c.slot], s.vals[c.slot] = c.kind.id, v
				step.Rolled = &Rolled{Slot: c.slot + 1, Unlock: true, Kind: c.kind.id, Add: v, Value: v}
			} else {
				tier := r.doc.Tiers[d.n(int64(len(r.doc.Tiers)))]
				raised := min(s.vals[c.slot]+it.incrementOf(c.kind, tier), it.capOf(c.kind))
				step.Rolled = &Rolled{Slot: c.slot + 1, Kind: c.kind.id, Tier: tier, Add: raised - s.vals[c.slot], Value: raised}
				s.vals[c.slot] = raised
			}
		}
		s.level++
		steps = append(steps, step)
	}
	if d.err != nil {
		return nil, nil, d.err
	}
	return r.write(cur, s), steps, nil
}

// sortedKeys returns a map's keys in order, so problems are reported in a stable order.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
