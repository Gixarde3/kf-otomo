package experiment

import (
	"strings"
)

// Ineligible content (design/37 §8). An experiment may not vary what a player's paid or random
// rewards are: gacha rates and loot tables. Showing two players different odds for the same
// purchase is the one experiment a live game cannot run honestly — published rates are a
// promise, and in several jurisdictions a legal one — so the platform refuses the definition
// rather than leaving it to review.
//
// The economy reads these from config namespaces (services/economy/internal/rules):
//
//   - economy.gacha is every gacha pool: its entries, weights, pity and duplicate rules. The
//     whole namespace is refused, at any pointer.
//   - economy.trust says what a reported match fact pays (p2p_host.facts maps a loot pickup
//     to a reward class) and how much one player may earn. The whole namespace is refused.
//   - economy.rules /classes is the named payouts every grant, claim, loot drop and
//     entitlement pays from: the loot table proper. Naming economy.rules as a whole, or any
//     pointer at or under /classes, is refused. Its other members (currencies, items, ceilings,
//     and so on) are not rewards and may be targeted.
//
// A namespace nested under a refused one (economy.gacha.anything) is refused with it. The shop
// (economy.shop) is not on the list: a price is shown before the player pays, so a price test
// misleads nobody about odds.
//
// Store products (economy.store_products, design/47) are refused too, for another reason: what a
// real-money purchase costs is the store's or the payment processor's price for the product id,
// set outside otomo, and a refund reverses exactly what the product granted. A variant there would
// make two players paying the same store price receive different grants, and a refund would have
// to know which. A price test on real money is two store products (two product ids, each with its
// own price), offered to different variants by the game and recorded as such.
var forbidden = []struct {
	namespace string
	// pointers, when non-nil, restricts the refusal to these subtrees of the namespace; naming
	// the namespace without a pointer is refused too, since it includes them.
	pointers []string
	// reason replaces the gacha-and-loot sentence for a namespace refused for another reason.
	reason string
}{
	{namespace: "economy.gacha"},
	{namespace: "economy.trust"},
	{namespace: "economy.rules", pointers: []string{"/classes"}},
	{namespace: "economy.store_products", reason: "economy.store_products is what a real-money store purchase grants, at a price set by the store; " +
		"an experiment may not vary it: offer a different store product to a variant instead"},
}

// SplitTarget splits a target into its namespace and JSON Pointer ("" when it names the whole
// namespace).
func SplitTarget(target string) (namespace, pointer string) {
	namespace, pointer, _ = strings.Cut(target, ":")
	return namespace, pointer
}

// ForbiddenTarget reports whether target names gacha rates or loot tables, and if so why.
func ForbiddenTarget(target string) (reason string, forbiddenTarget bool) {
	ns, ptr := SplitTarget(target)
	for _, f := range forbidden {
		if ns != f.namespace && !strings.HasPrefix(ns, f.namespace+".") {
			continue
		}
		if f.reason != "" {
			return f.reason, true
		}
		if f.pointers == nil || ns != f.namespace {
			return f.namespace + " holds gacha rates or loot tables, which an experiment may not vary", true
		}
		if ptr == "" {
			return f.namespace + " includes " + strings.Join(f.pointers, ", ") + " (loot and reward payouts), which an experiment may not vary; name the members it changes instead", true
		}
		for _, p := range f.pointers {
			if pointerWithin(ptr, p) {
				return f.namespace + ":" + p + " is the loot and reward payout table, which an experiment may not vary", true
			}
		}
	}
	return "", false
}

// pointerWithin reports whether JSON Pointer ptr is root or a descendant of it.
func pointerWithin(ptr, root string) bool {
	return ptr == root || strings.HasPrefix(ptr, root+"/")
}
