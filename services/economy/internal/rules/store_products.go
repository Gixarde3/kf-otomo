package rules

import (
	"fmt"
	"sort"
	"strings"
)

// NamespaceStoreProducts is the sixth server-audience document (design/47): which product a
// store transaction or a web payment is for, and what the economy grants for it. It is optional.
// Without it every verified purchase is refused as an unknown product, which is the honest answer
// of a deployment that has not said what anything sells for.
const NamespaceStoreProducts = "economy.store_products"

// The refund policies (design/47 §5): what a refund or a revocation does when the player has
// already spent some of what the purchase granted. None of them takes a balance below zero.
const (
	// RefundClawback takes back what is left of each grant and writes the rest off.
	RefundClawback = "clawback"
	// RefundFlag takes back what is left and marks the purchase for staff review when anything
	// could not be taken. It is the default: nothing is lost silently and no balance is negative.
	RefundFlag = "flag"
	// RefundDebt takes back what is left and records the rest as a debt, which the player's next
	// store or web purchases of the same currency pay off before they credit anything.
	RefundDebt = "debt"
)

// StoreHookPrefix is how a before_purchase hook names a store product (design/44, design/47): the
// subject's offer is "store:<product id>", so a binding can match store products and shop offers
// without the two id spaces colliding.
const StoreHookPrefix = "store:"

// The product kinds. A kind changes what the economy asks the store, not what it grants: a
// subscription is verified through the store's subscription read and granted once per period.
const (
	ProductConsumable    = "consumable"
	ProductNonConsumable = "non_consumable"
	ProductSubscription  = "subscription"
)

// storeKeyPattern says whether s may name a store or processor in a product's stores map. A web
// payment driver is named by its driver name, so a driver added later as a module is a new key
// here and nothing else.
func storeKeyPattern(s string) bool { return validName(s, 32) && !strings.Contains(s, ":") }

// maxStoreProductID bounds a store's own product id: Apple and Google allow 100 characters or so,
// and a processor's price id is shorter.
const maxStoreProductID = 200

// storeProductsDocument is the economy.store_products namespace.
type storeProductsDocument struct {
	RefundPolicy string                 `json:"refund_policy"`
	Products     []storeProductDocument `json:"products"`
}

type storeProductDocument struct {
	ID           string            `json:"id"`
	Kind         string            `json:"kind"`
	Stores       map[string]string `json:"stores"`
	Grants       []Granted         `json:"grants"`
	Value        int64             `json:"value"`
	RefundPolicy string            `json:"refund_policy"`
	Description  string            `json:"description"`
}

// StoreProduct is one thing a store or a web payment sells: the product ids it is known by in
// each store, what one purchase of it grants, the value a minor's purchase cap counts, and the
// refund policy that applies to it.
type StoreProduct struct {
	ID     string
	Kind   string
	Stores map[string]string
	Grants []Granted
	// Value is the amount the minors' purchase cap counts for one purchase, in whatever unit the
	// operator states the cap in (typically the minor units of the main price tier). It is not a
	// price: a store sets its own prices per storefront and reports them on the transaction.
	Value        int64
	RefundPolicy string
	Description  string
}

// StoreProducts is the validated document. A nil value has no products and the flag policy.
type StoreProducts struct {
	policy   string
	products map[string]StoreProduct
	ids      []string
	// byStore maps "<store>\x00<store product id>" to the product id.
	byStore map[string]string
}

// RefundPolicy is the document's default policy.
func (p *StoreProducts) RefundPolicy() string {
	if p == nil || p.policy == "" {
		return RefundFlag
	}
	return p.policy
}

// Product returns the product called id.
func (p *StoreProducts) Product(id string) (StoreProduct, bool) {
	if p == nil {
		return StoreProduct{}, false
	}
	prod, ok := p.products[id]
	return prod, ok
}

// ForStore returns the product a store's own product id maps to.
func (p *StoreProducts) ForStore(store, storeProductID string) (StoreProduct, bool) {
	if p == nil {
		return StoreProduct{}, false
	}
	id, ok := p.byStore[store+"\x00"+storeProductID]
	if !ok {
		return StoreProduct{}, false
	}
	return p.products[id], true
}

// Products lists every product, sorted by id.
func (p *StoreProducts) Products() []StoreProduct {
	if p == nil {
		return nil
	}
	out := make([]StoreProduct, 0, len(p.ids))
	for _, id := range p.ids {
		out = append(out, p.products[id])
	}
	return out
}

// PolicyFor is the product's own policy, or the document's.
func (p *StoreProducts) PolicyFor(prod StoreProduct) string {
	if prod.RefundPolicy != "" {
		return prod.RefundPolicy
	}
	return p.RefundPolicy()
}

// StoreProducts returns the store product mapping. Nil when no document was published.
func (s *Set) StoreProducts() *StoreProducts {
	if s == nil {
		return nil
	}
	return s.storeProducts
}

func validRefundPolicy(p string) bool {
	return p == RefundClawback || p == RefundFlag || p == RefundDebt
}

// loadStoreProductsDocument validates economy.store_products into the set. It runs after the rules
// document, so a grant is checked against the currencies and items in force.
func (s *Set) loadStoreProductsDocument(doc storeProductsDocument) []string {
	var problems []string
	out := &StoreProducts{policy: doc.RefundPolicy, products: map[string]StoreProduct{}, byStore: map[string]string{}}
	if doc.RefundPolicy != "" && !validRefundPolicy(doc.RefundPolicy) {
		problems = append(problems, fmt.Sprintf("%s: refund_policy %q is not clawback, flag or debt", NamespaceStoreProducts, doc.RefundPolicy))
	}
	for _, d := range doc.Products {
		where := "store product " + d.ID
		if !validName(d.ID, maxNameLength) {
			problems = append(problems, fmt.Sprintf("store product %q is not 1-%d characters of [a-z0-9._:-]", d.ID, maxNameLength))
			continue
		}
		if _, dup := out.products[d.ID]; dup {
			problems = append(problems, fmt.Sprintf("store product %q is declared twice", d.ID))
			continue
		}
		kind := d.Kind
		if kind == "" {
			kind = ProductConsumable
		}
		if kind != ProductConsumable && kind != ProductNonConsumable && kind != ProductSubscription {
			problems = append(problems, fmt.Sprintf("%s: kind %q is not consumable, non_consumable or subscription", where, d.Kind))
			continue
		}
		if len(d.Stores) == 0 {
			problems = append(problems, fmt.Sprintf("%s names no store: a product nobody sells cannot be bought", where))
			continue
		}
		bad := false
		for store, sku := range d.Stores {
			if !storeKeyPattern(store) {
				problems = append(problems, fmt.Sprintf("%s: store %q is not 1-32 characters of [a-z0-9._-]", where, store))
				bad = true
				continue
			}
			if sku == "" || len(sku) > maxStoreProductID || strings.ContainsAny(sku, "\x00\n\r\t ") {
				problems = append(problems, fmt.Sprintf("%s: the %s product id must be 1-%d printable characters without spaces", where, store, maxStoreProductID))
				bad = true
				continue
			}
			if other, taken := out.byStore[store+"\x00"+sku]; taken {
				problems = append(problems, fmt.Sprintf("%s: %s product id %q is already mapped to %q", where, store, sku, other))
				bad = true
			}
		}
		if bad {
			continue
		}
		if len(d.Grants) == 0 {
			problems = append(problems, fmt.Sprintf("%s grants nothing", where))
			continue
		}
		grants, grantProblems := s.validateGrants(where, d.Grants)
		if len(grantProblems) > 0 {
			problems = append(problems, grantProblems...)
			continue
		}
		if d.Value < 0 {
			problems = append(problems, fmt.Sprintf("%s: value %d is negative", where, d.Value))
			continue
		}
		if d.RefundPolicy != "" && !validRefundPolicy(d.RefundPolicy) {
			problems = append(problems, fmt.Sprintf("%s: refund_policy %q is not clawback, flag or debt", where, d.RefundPolicy))
			continue
		}
		if len(d.Description) > maxDescriptionLength {
			problems = append(problems, fmt.Sprintf("%s: the description is longer than %d characters", where, maxDescriptionLength))
			continue
		}
		stores := make(map[string]string, len(d.Stores))
		for store, sku := range d.Stores {
			stores[store] = sku
			out.byStore[store+"\x00"+sku] = d.ID
		}
		out.products[d.ID] = StoreProduct{ID: d.ID, Kind: kind, Stores: stores, Grants: grants, Value: d.Value,
			RefundPolicy: d.RefundPolicy, Description: d.Description}
		out.ids = append(out.ids, d.ID)
	}
	sort.Strings(out.ids)
	s.storeProducts = out
	return problems
}
