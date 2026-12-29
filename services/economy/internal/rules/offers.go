package rules

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// shopDocument is the economy.shop namespace.
type shopDocument struct {
	Offers []Offer `json:"offers"`
}

// Offer is one thing a shop sells: what it costs, what it grants, how often one player may buy
// it, and when it is on the shelf.
//
// The unit sold is one offer. A quantity on a purchase multiplies both the cost and the grants
// and counts against the limit as that many offers, which is what a "buy 10" button means and
// what keeps the limit arithmetic honest either way.
type Offer struct {
	ID     string    `json:"id"`
	Cost   []Granted `json:"cost"`
	Grants []Granted `json:"grants"`
	Limit  Limit     `json:"limit"`
	Window Window    `json:"window"`

	// Experiment and Variants make the offer a variant point (design/37 §10.3): the player's
	// variant's cost, grants and limit replace the offer's. Resolve with Set.OfferFor; an offer
	// read with Set.Offer is the offer as written, the control's.
	Experiment string                  `json:"$experiment,omitempty"`
	Variants   map[string]OfferVariant `json:"$variants,omitempty"`
}

// Limit is how many times one player may buy an offer inside Window. Count 0 means no limit,
// which is the shape a permanent catalogue item has.
//
// It is a rolling window over the purchase rows themselves rather than a counter, for the same
// reason T3's ceilings are: a counter has a boundary, and a boundary is something a retry can
// straddle.
type Limit struct {
	Count  int64    `json:"count"`
	Window Duration `json:"window"`
}

// Window is when an offer is on the shelf. A zero Start or End is open-ended, so an offer with
// neither is always available.
type Window struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// windowDocument is the JSON shape of Window: RFC 3339 strings, empty for open-ended.
type windowDocument struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// UnmarshalJSON accepts the document's string form.
func (w *Window) UnmarshalJSON(body []byte) error {
	var doc windowDocument
	if err := strictUnmarshal(body, &doc); err != nil {
		return err
	}
	var err error
	if doc.Start != "" {
		if w.Start, err = time.Parse(time.RFC3339, doc.Start); err != nil {
			return fmt.Errorf("start %q is not RFC 3339", doc.Start)
		}
	}
	if doc.End != "" {
		if w.End, err = time.Parse(time.RFC3339, doc.End); err != nil {
			return fmt.Errorf("end %q is not RFC 3339", doc.End)
		}
	}
	if !w.Start.IsZero() && !w.End.IsZero() && !w.End.After(w.Start) {
		return fmt.Errorf("the window ends at or before it starts")
	}
	return nil
}

// MarshalJSON writes the string form back, so a document round-trips.
func (w Window) MarshalJSON() ([]byte, error) {
	doc := windowDocument{}
	if !w.Start.IsZero() {
		doc.Start = w.Start.UTC().Format(time.RFC3339)
	}
	if !w.End.IsZero() {
		doc.End = w.End.UTC().Format(time.RFC3339)
	}
	return marshalNoEscape(doc)
}

// OpenAt reports whether the window includes t.
func (w Window) OpenAt(t time.Time) bool {
	if !w.Start.IsZero() && t.Before(w.Start) {
		return false
	}
	if !w.End.IsZero() && !t.Before(w.End) {
		return false
	}
	return true
}

// loadShopDocument validates economy.shop into the set.
func (s *Set) loadShopDocument(doc shopDocument) []string {
	var problems []string
	for _, o := range doc.Offers {
		if !validName(o.ID, maxNameLength) {
			problems = append(problems, fmt.Sprintf("offer %q is not 1-%d characters of [a-z0-9._:-]", o.ID, maxNameLength))
			continue
		}
		if _, dup := s.offers[o.ID]; dup {
			problems = append(problems, fmt.Sprintf("offer %q is declared twice", o.ID))
			continue
		}
		checked, offerProblems := s.checkOffer(o.ID, o)
		if len(offerProblems) > 0 {
			problems = append(problems, offerProblems...)
			continue
		}
		variants, variantProblems := s.checkOfferVariants(checked)
		if len(variantProblems) > 0 {
			problems = append(problems, variantProblems...)
			continue
		}
		if variants != nil {
			s.offerVariants[o.ID] = variants
		}
		s.offers[o.ID] = checked
		s.offerIDs = append(s.offerIDs, o.ID)
	}
	sort.Strings(s.offerIDs)
	return problems
}

// checkOffer validates one offer's price, grants and limit, and returns it with its cost and
// grants in canonical order. where names it in a problem: the offer, or the offer's variant.
func (s *Set) checkOffer(where string, o Offer) (Offer, []string) {
	if len(o.Cost) == 0 {
		return o, []string{fmt.Sprintf("offer %q costs nothing", where)}
	}
	if len(o.Grants) == 0 {
		return o, []string{fmt.Sprintf("offer %q grants nothing", where)}
	}
	if s.validateCost("offer "+where+" cost", o.Cost) {
		return o, []string{fmt.Sprintf("offer %q has an invalid cost: money only, positive, no repeats, every currency declared", where)}
	}
	if same, currency := paysItsOwnCost(o); same {
		// An offer that grants the currency it costs is a mint with a step in front of it:
		// 1 coin in, 1,000,000 out, and no ceiling catches it because the player bought it.
		return o, []string{fmt.Sprintf("offer %q both charges and grants %q; an offer may not pay out the currency it costs", where, currency)}
	}
	grants, grantProblems := s.validateGrants("offer "+where, o.Grants)
	if len(grantProblems) > 0 {
		return o, grantProblems
	}
	if o.Limit.Count < 0 {
		return o, []string{fmt.Sprintf("offer %q has a negative limit", where)}
	}
	if o.Limit.Count > 0 && o.Limit.Window.Std() <= 0 {
		return o, []string{fmt.Sprintf("offer %q has a limit but no window: set limit.window (e.g. \"168h\") or leave count 0 for unlimited", where)}
	}
	o.Cost = append([]Granted(nil), o.Cost...)
	sortGrants(o.Cost)
	o.Grants = grants
	return o, nil
}

// checkOfferVariants validates an offer's variant point: its experiment and variants exist, and
// every variant's offer passes the same checks as the offer itself. It returns each variant's
// resolved offer, or nil when the offer is not a variant point.
func (s *Set) checkOfferVariants(o Offer) (map[string]Offer, []string) {
	if o.Experiment == "" {
		if len(o.Variants) > 0 {
			return nil, []string{fmt.Sprintf("offer %q lists $variants without $experiment", o.ID)}
		}
		return nil, nil
	}
	ids := make([]string, 0, len(o.Variants))
	for v := range o.Variants {
		ids = append(ids, v)
	}
	sort.Strings(ids)
	problems := s.checkPoint(fmt.Sprintf("offer %q", o.ID), o.Experiment, ids)
	out := make(map[string]Offer, len(ids))
	for _, v := range ids {
		resolved, p := s.checkOffer(o.ID+" variant "+v, o.merged(o.Variants[v]))
		problems = append(problems, p...)
		out[v] = resolved
	}
	return out, problems
}

// paysItsOwnCost reports whether an offer grants a currency it also charges, which is the one shape
// that lets a document create money rather than move it.
func paysItsOwnCost(o Offer) (bool, string) {
	costs := map[string]bool{}
	for _, c := range o.Cost {
		costs[c.Currency] = true
	}
	for _, g := range o.Grants {
		if g.Currency != "" && costs[g.Currency] {
			return true, g.Currency
		}
	}
	return false, ""
}

// checkCurrencyCycles refuses a loop of currency payouts across the shop and the gacha.
//
// The per-document checks catch the one-step case (an offer that grants what it costs) and the
// conversion case (a pool that pays its own cost). Two documents can still close a loop between
// them — coin buys a ticket, the ticket buys coin — and a loop is a mint with a click in the middle,
// whatever each step's rate happens to be. A shop whose currencies form a cycle is a mistake far more
// often than a design, so it is refused rather than rate-checked.
func (s *Set) checkCurrencyCycles() []string {
	edges := map[string][]string{}
	add := func(from, to string) {
		if from == "" || to == "" || from == to {
			return
		}
		edges[from] = append(edges[from], to)
	}
	for _, id := range s.offerIDs {
		o := s.offers[id]
		for _, cost := range o.Cost {
			for _, g := range o.Grants {
				add(cost.Currency, g.Currency)
			}
		}
	}
	for _, id := range s.poolIDs {
		pool := s.pools[id]
		// copy_currency pays its currency exactly as currency does, so it closes a loop the same way.
		if !pool.Duplicates.Pays() {
			continue
		}
		for _, cost := range pool.Cost {
			add(cost.Currency, pool.Duplicates.Currency)
		}
	}

	const (
		white = 0
		grey  = 1
		black = 2
	)
	colour := map[string]int{}
	var problems []string

	var visit func(from string, path []string) bool
	visit = func(from string, path []string) bool {
		colour[from] = grey
		path = append(path, from)
		for _, to := range edges[from] {
			switch colour[to] {
			case grey:
				cycle := append(append([]string(nil), path...), to)
				problems = append(problems, fmt.Sprintf(
					"the shop's currencies form a loop (%s); a currency may not buy its way back to itself through offers or duplicate conversions",
					strings.Join(cycle, " -> ")))
				return true
			case white:
				if visit(to, path) {
					return true
				}
			}
		}
		colour[from] = black
		return false
	}
	names := make([]string, 0, len(edges))
	for from := range edges {
		names = append(names, from)
	}
	sort.Strings(names)
	for _, from := range names {
		if colour[from] == white && visit(from, nil) {
			break
		}
	}
	return problems
}
