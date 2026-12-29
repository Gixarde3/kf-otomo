package rules

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// gachaDocument is the economy.gacha namespace.
type gachaDocument struct {
	Pools []Pool `json:"pools"`
}

// The duplicate policies a pool may name. The first three are the ones design/24 §5.4 lists,
// expressed without a game's vocabulary: a duplicate becomes currency, becomes a redraw, or is
// simply kept as nothing. The fourth is the first two halves of a levelling game's answer: the
// duplicate is kept as a counted copy *and* pays currency.
const (
	// DuplicateCurrency pays the pool's Duplicates.Currency by Duplicates.Amount for a
	// duplicate. Fragments and shards are currencies here; this service has no fourth journal.
	DuplicateCurrency = "currency"
	// DuplicateReroll draws again, up to Duplicates.Attempts times, and keeps the last draw
	// when every attempt is a duplicate.
	DuplicateReroll = "reroll"
	// DuplicateIgnore records the duplicate and pays nothing.
	DuplicateIgnore = "ignore"
	// DuplicateCopyCurrency grants one of the duplicate's copy item (Duplicates.CopyItem, read
	// against the drawn item) and also pays Duplicates.Currency by Duplicates.Amount, in the
	// roll's own transaction. A possession is one row per item id, so the copy is a separate,
	// stackable item: that is what a level-up can later spend without spending the possession.
	DuplicateCopyCurrency = "copy_currency"
)

// CopyItemToken is the placeholder a copy_item may carry for the drawn item's own id: the part
// after its first ':' (the whole id when it has none). "gem_copy:{id}" turns a duplicate
// "gem:3010001" into "gem_copy:3010001", so one pool can name a copy per entry without
// listing them.
const CopyItemToken = "{id}"

// Pool is one gacha: what a roll costs, what it can drop, how pity works, and what a duplicate
// becomes.
//
// The service rolls it; the pool decides what is in it. That split is what keeps this
// game-agnostic: "only items of one kind" is a statement about a pool's entries, not a rule in code.
type Pool struct {
	ID      string    `json:"id"`
	Cost    []Granted `json:"cost"`
	Entries []Entry   `json:"entries"`
	Pity    Pity      `json:"pity"`
	// MaxCount is how many draws one purchase may ask for on this pool, besides an exact
	// declared bundle. 0 means the caller's generic default; a pool may set 1 to sell single
	// draws only.
	MaxCount int64 `json:"max_count,omitempty"`
	// Duplicates decides what happens when a draw lands on a possession the player already
	// has. A stackable entry is stacked instead, so the policy is only consulted for a
	// possession.
	Duplicates Duplicates `json:"duplicates"`
	Window     Window     `json:"window"`
	// Bundle is the multi-pull this pool sells: one purchase that draws Count times, for the
	// bundle's own cost when it declares one (an eleven-pull priced as ten), otherwise for the
	// pool's cost multiplied by its count. A pool without one sells single draws only, which is
	// the honest default — most pools are one button.
	Bundle *Bundle `json:"bundle,omitempty"`
	// Listed is whether the pool appears in a player's pool list before that player has rolled
	// it. Absent means listed. An unlisted pool is not closed: it can still be rolled by id, and
	// once a player has rolled it, it appears for that player.
	Listed *bool `json:"listed,omitempty"`
	// PaymentMatch lets a caller roll the pool by naming its exact cost instead of its id.
	// Such a pool sells single draws only, so it declares neither a bundle nor a max_count above 1.
	PaymentMatch bool `json:"payment_match,omitempty"`
}

// IsListed reports whether the pool is shown to players who have not rolled it.
func (p Pool) IsListed() bool { return p.Listed == nil || *p.Listed }

// costKey is a cost as one comparable string, order-insensitive. A cost entry names a currency or
// an item and an amount, so two costs with the same key are the same multiset.
func costKey(cost []Granted) string {
	sorted := append([]Granted(nil), cost...)
	sortGrants(sorted)
	var b strings.Builder
	for _, g := range sorted {
		b.WriteString(g.Currency)
		b.WriteByte(0)
		b.WriteString(g.Item)
		b.WriteByte(0)
		b.WriteString(strconv.FormatInt(g.Amount, 10))
		b.WriteByte(1)
	}
	return b.String()
}

// PoolForPayment finds the payment_match pool whose cost is exactly payment, as a multiset, and
// whose window is open at now. Load guarantees at most one pool has a given cost, so the answer
// is unambiguous.
func (s *Set) PoolForPayment(payment []Granted, now time.Time) (Pool, bool) {
	if s == nil || len(payment) == 0 {
		return Pool{}, false
	}
	key := costKey(payment)
	for _, id := range s.poolIDs {
		p := s.pools[id]
		if p.PaymentMatch && p.Window.OpenAt(now) && costKey(p.Cost) == key {
			return p, true
		}
	}
	return Pool{}, false
}

// Bundle is a pool's multi-pull: how many draws one purchase buys.
//
// It is declared by the pool rather than requested freely by the caller, because the ceiling on a
// single roll exists to stop one request spending a wallet, and a bundle is the one case where a
// game has priced a bigger purchase on purpose.
type Bundle struct {
	Count int64 `json:"count"`
	// Cost is what the whole bundle costs, when the game prices it apart from Count single
	// draws. Absent, the bundle costs the pool's cost times Count. Same rules as a pool cost.
	Cost []Granted `json:"cost,omitempty"`
}

// PriceOf is what count draws of this pool cost in one purchase: the bundle's own cost for
// exactly the declared bundle when it names one, otherwise the pool's cost times count.
func (p Pool) PriceOf(count int64) []Granted {
	if p.Bundle != nil && count == p.Bundle.Count && len(p.Bundle.Cost) > 0 {
		return append([]Granted(nil), p.Bundle.Cost...)
	}
	out := make([]Granted, 0, len(p.Cost))
	for _, c := range p.Cost {
		c.Amount *= count
		out = append(out, c)
	}
	return out
}

// MaxBundleCount bounds a declared bundle. It is a bound on one transaction, not a policy: a gacha
// that wants to sell a hundred draws at once may, and one that asks for a thousand is refused
// rather than attempted.
const MaxBundleCount = 100

// EffectiveMaxCount is the most draws one purchase may ask for, bundle aside: the pool's own
// MaxCount when it declares one, otherwise defaultMax.
func (p Pool) EffectiveMaxCount(defaultMax int64) int64 {
	if p.MaxCount > 0 {
		return p.MaxCount
	}
	return defaultMax
}

// AllowsCount reports whether the pool sells count draws in one purchase: any count up to the
// pool's effective maximum, or exactly the bundle the pool declares. defaultMax is the ledger's
// generic default, used only when the pool declares no max_count, so this file owns the rule
// without restating that number.
func (p Pool) AllowsCount(count, defaultMax int64) bool {
	switch {
	case count <= 0:
		return false
	case count <= p.EffectiveMaxCount(defaultMax):
		return true
	case p.Bundle == nil:
		return false
	default:
		return count == p.Bundle.Count
	}
}

// Entry is one thing a pool can drop: an item, a weight, and the rarity label pity is expressed
// in. Weights are relative — only their sum and their ratios matter — and the service never
// normalises them into a float.
type Entry struct {
	Item   string `json:"item"`
	Weight int64  `json:"weight"`
	Rarity string `json:"rarity"`
}

// Pity is the ceiling on a run of bad luck: after `After` consecutive draws that dropped nothing
// whose rarity is a target, the next draw takes a target rarity. After 0 disables it.
//
// The target is declared either as Rarity (one label, the shorthand) or as Rarities (a set),
// never both.
type Pity struct {
	After    int64    `json:"after"`
	Rarity   string   `json:"rarity"`
	Rarities []string `json:"rarities,omitempty"`
}

// Targets is the effective set of target rarities: Rarities when declared, otherwise the single
// Rarity. It is empty when neither is set.
func (y Pity) Targets() []string {
	if len(y.Rarities) > 0 {
		return y.Rarities
	}
	if y.Rarity != "" {
		return []string{y.Rarity}
	}
	return nil
}

// Hits reports whether rarity is one of the targets.
func (y Pity) Hits(rarity string) bool {
	for _, t := range y.Targets() {
		if t == rarity {
			return true
		}
	}
	return false
}

// Duplicates is a pool's duplicate rule.
type Duplicates struct {
	Policy   string `json:"policy"`
	Currency string `json:"currency"`
	Amount   int64  `json:"amount"`
	// Attempts bounds a reroll, so a pool whose every entry is already owned cannot loop for
	// ever. Defaulted to 8 when the policy is reroll and the document leaves it 0.
	Attempts int64 `json:"attempts"`
	// CopyItem is what a copy_currency duplicate grants one of, besides the currency. It may
	// carry CopyItemToken; absent, it is the drawn item itself. Load requires every possession
	// entry's copy to be a declared, stackable item, so in practice a pool of possessions names
	// one. Only copy_currency reads it, and any other policy that declares it is refused.
	CopyItem string `json:"copy_item,omitempty"`
}

// Pays reports whether the policy pays Currency by Amount for a duplicate.
func (d Duplicates) Pays() bool {
	return d.Policy == DuplicateCurrency || d.Policy == DuplicateCopyCurrency
}

// CopyItemFor is the item a copy_currency duplicate of drawn grants one of: CopyItem with
// CopyItemToken replaced by drawn's own id, or drawn itself when CopyItem is empty.
func (d Duplicates) CopyItemFor(drawn string) string {
	if d.CopyItem == "" {
		return drawn
	}
	local := drawn
	if i := strings.IndexByte(drawn, ':'); i >= 0 {
		local = drawn[i+1:]
	}
	return strings.ReplaceAll(d.CopyItem, CopyItemToken, local)
}

// TotalWeight is the sum of every entry's weight, which is what one draw is measured against.
func (p Pool) TotalWeight() int64 {
	var total int64
	for _, e := range p.Entries {
		total += e.Weight
	}
	return total
}

// EntriesOfRarity lists the entries carrying a rarity label, in declared order.
func (p Pool) EntriesOfRarity(rarity string) []Entry {
	out := make([]Entry, 0, len(p.Entries))
	for _, e := range p.Entries {
		if e.Rarity == rarity {
			out = append(out, e)
		}
	}
	return out
}

// EntriesOfRarities lists the entries carrying any of the given rarity labels, in declared order.
func (p Pool) EntriesOfRarities(rarities []string) []Entry {
	out := make([]Entry, 0, len(p.Entries))
	for _, e := range p.Entries {
		for _, r := range rarities {
			if e.Rarity == r {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

// loadGachaDocument validates economy.gacha into the set.
func (s *Set) loadGachaDocument(doc gachaDocument) []string {
	var problems []string
	matchCosts := map[string]string{} // cost key -> the payment_match pool that owns it
	for _, p := range doc.Pools {
		if !validName(p.ID, maxNameLength) {
			problems = append(problems, fmt.Sprintf("pool %q is not 1-%d characters of [a-z0-9._:-]", p.ID, maxNameLength))
			continue
		}
		if _, dup := s.pools[p.ID]; dup {
			problems = append(problems, fmt.Sprintf("pool %q is declared twice", p.ID))
			continue
		}
		if len(p.Cost) == 0 {
			problems = append(problems, fmt.Sprintf("pool %q costs nothing", p.ID))
			continue
		}
		if s.validatePoolCost(p.Cost) {
			problems = append(problems, fmt.Sprintf("pool %q has an invalid cost: each entry is a currency or an item with a positive amount, no repeats, every currency declared, every item declared and stackable", p.ID))
			continue
		}
		if len(p.Entries) == 0 {
			problems = append(problems, fmt.Sprintf("pool %q has no entries", p.ID))
			continue
		}
		bad := false
		seen := map[string]bool{}
		for _, e := range p.Entries {
			switch {
			case e.Item == "":
				problems = append(problems, fmt.Sprintf("pool %q has an entry with no item", p.ID))
				bad = true
			case e.Weight <= 0:
				problems = append(problems, fmt.Sprintf("pool %q entry %q has weight %d; a weight must be positive", p.ID, e.Item, e.Weight))
				bad = true
			case seen[e.Item]:
				problems = append(problems, fmt.Sprintf("pool %q lists %q twice", p.ID, e.Item))
				bad = true
			}
			if _, known := s.items[e.Item]; !known {
				problems = append(problems, fmt.Sprintf("pool %q drops unknown item %q", p.ID, e.Item))
				bad = true
			}
			seen[e.Item] = true
		}
		if bad {
			continue
		}
		if p.Pity.After < 0 {
			problems = append(problems, fmt.Sprintf("pool %q has pity.after %d; it must not be negative", p.ID, p.Pity.After))
			continue
		}
		if p.MaxCount < 0 || p.MaxCount > MaxBundleCount {
			problems = append(problems, fmt.Sprintf("pool %q has max_count %d; it is 1-%d, or absent for the default",
				p.ID, p.MaxCount, MaxBundleCount))
			continue
		}
		if p.PaymentMatch && (p.Bundle != nil || p.MaxCount > 1) {
			problems = append(problems, fmt.Sprintf("pool %q is payment_match and also declares a bundle or a max_count above 1; a payment-matched pool sells single draws only", p.ID))
			continue
		}
		if p.PaymentMatch {
			key := costKey(p.Cost)
			if other, taken := matchCosts[key]; taken {
				problems = append(problems, fmt.Sprintf("pools %q and %q are both payment_match with the same cost; a payment must name one pool", other, p.ID))
				continue
			}
			matchCosts[key] = p.ID
		}
		if p.Pity.Rarity != "" && len(p.Pity.Rarities) > 0 {
			problems = append(problems, fmt.Sprintf("pool %q declares both pity.rarity and pity.rarities; declare one", p.ID))
			continue
		}
		labelsBad := false
		labels := map[string]bool{}
		for _, r := range p.Pity.Rarities {
			switch {
			case r == "":
				problems = append(problems, fmt.Sprintf("pool %q has an empty label in pity.rarities", p.ID))
				labelsBad = true
			case labels[r]:
				problems = append(problems, fmt.Sprintf("pool %q lists pity rarity %q twice", p.ID, r))
				labelsBad = true
			}
			labels[r] = true
		}
		if labelsBad {
			continue
		}
		if p.Bundle != nil && (p.Bundle.Count < 2 || p.Bundle.Count > MaxBundleCount) {
			problems = append(problems, fmt.Sprintf("pool %q declares a bundle of %d; a bundle is 2-%d draws and a single draw is the pool itself",
				p.ID, p.Bundle.Count, MaxBundleCount))
			continue
		}
		if p.Bundle != nil && len(p.Bundle.Cost) > 0 && s.validatePoolCost(p.Bundle.Cost) {
			problems = append(problems, fmt.Sprintf("pool %q has an invalid bundle cost: each entry is a currency or an item with a positive amount, no repeats, every currency declared, every item declared and stackable", p.ID))
			continue
		}
		if p.Pity.After > 0 {
			missing := false
			for _, r := range p.Pity.Targets() {
				if len(p.EntriesOfRarity(r)) == 0 {
					problems = append(problems, fmt.Sprintf("pool %q has pity on rarity %q but no entry carries it", p.ID, r))
					missing = true
				}
			}
			if missing {
				continue
			}
		}
		if p.Duplicates.CopyItem != "" && p.Duplicates.Policy != DuplicateCopyCurrency {
			problems = append(problems, fmt.Sprintf("pool %q names a copy_item under duplicate policy %q; only %s grants one",
				p.ID, p.Duplicates.Policy, DuplicateCopyCurrency))
			continue
		}
		switch p.Duplicates.Policy {
		case "":
			p.Duplicates.Policy = DuplicateIgnore
		case DuplicateIgnore, DuplicateReroll:
		case DuplicateCurrency, DuplicateCopyCurrency:
			if !s.known[p.Duplicates.Currency] {
				problems = append(problems, fmt.Sprintf("pool %q converts duplicates to unknown currency %q", p.ID, p.Duplicates.Currency))
				continue
			}
			if p.Duplicates.Amount <= 0 {
				problems = append(problems, fmt.Sprintf("pool %q converts duplicates for %d; the amount must be positive", p.ID, p.Duplicates.Amount))
				continue
			}
			for _, cost := range p.Cost {
				if cost.Currency == p.Duplicates.Currency {
					problems = append(problems, fmt.Sprintf("pool %q converts duplicates into %q, the currency it costs; that is a loop, not a conversion", p.ID, cost.Currency))
					break
				}
			}
			if p.Duplicates.Policy == DuplicateCopyCurrency {
				if msgs := s.copyItemProblems(p); len(msgs) > 0 {
					problems = append(problems, msgs...)
					continue
				}
			}
		default:
			problems = append(problems, fmt.Sprintf("pool %q has duplicate policy %q; want one of %s, %s, %s, %s",
				p.ID, p.Duplicates.Policy, DuplicateIgnore, DuplicateCurrency, DuplicateReroll, DuplicateCopyCurrency))
			continue
		}
		if p.Duplicates.Policy == DuplicateReroll && p.Duplicates.Attempts <= 0 {
			p.Duplicates.Attempts = 8
		}
		sortGrants(p.Cost)
		if p.Bundle != nil {
			sortGrants(p.Bundle.Cost)
		}
		// Entries are ordered by item id so two calls — and the record support reads back —
		// agree about the pool's contents.
		sort.SliceStable(p.Entries, func(i, j int) bool { return p.Entries[i].Item < p.Entries[j].Item })
		s.pools[p.ID] = p
		s.poolIDs = append(s.poolIDs, p.ID)
	}
	sort.Strings(s.poolIDs)
	return problems
}

// copyItemProblems checks a copy_currency pool's copy item against every entry that can be a
// duplicate. Only a possession (a non-stackable entry) is ever a duplicate — a stackable entry is
// stacked — so a stackable entry's copy is not checked.
//
// Each possession's copy must be a declared, stackable item: a possession cannot be granted twice,
// so a copy that resolves to one (the drawn item itself, when copy_item is absent) would pay the
// currency and grant nothing. And it must not be an item the pool costs, which is the item form of
// the loop the currency check refuses.
func (s *Set) copyItemProblems(p Pool) []string {
	costs := map[string]bool{}
	for _, c := range p.Cost {
		if c.Item != "" {
			costs[c.Item] = true
		}
	}
	if p.Bundle != nil {
		for _, c := range p.Bundle.Cost {
			if c.Item != "" {
				costs[c.Item] = true
			}
		}
	}
	var problems []string
	for _, e := range p.Entries {
		if s.items[e.Item].Stackable {
			continue
		}
		copyItem := p.Duplicates.CopyItemFor(e.Item)
		it, declared := s.items[copyItem]
		switch {
		case !declared:
			problems = append(problems, fmt.Sprintf("pool %q gives a duplicate of %q the copy %q, which is not a declared item", p.ID, e.Item, copyItem))
		case !it.Stackable:
			problems = append(problems, fmt.Sprintf("pool %q gives a duplicate of %q the copy %q, which is not stackable; a possession cannot be granted twice, so the copy would be lost", p.ID, e.Item, copyItem))
		case costs[copyItem]:
			problems = append(problems, fmt.Sprintf("pool %q gives a duplicate the copy %q, an item it costs; that is a loop, not a conversion", p.ID, copyItem))
		}
		if len(problems) >= 5 {
			// One mistyped template fails every entry the same way; five say so without a wall.
			problems = append(problems, fmt.Sprintf("pool %q: further copy_item problems not listed", p.ID))
			break
		}
	}
	return problems
}
