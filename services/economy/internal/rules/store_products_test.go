package rules

import (
	"strings"
	"testing"
)

const storeRules = `{"currencies": ["gems"], "items": [{"id": "skin.a", "stackable": false}], "classes": {"x": [{"currency": "gems", "amount": 1}]}}`

func loadStore(t *testing.T, doc string) (*Set, error) {
	t.Helper()
	return Load(map[string][]byte{NamespaceRules: []byte(storeRules), NamespaceStoreProducts: []byte(doc)}, "r", "config")
}

func TestStoreProductsLoad(t *testing.T) {
	set, err := loadStore(t, `{"refund_policy": "debt", "products": [
		{"id": "gems.100", "stores": {"apple": "com.example.gems100", "google": "gems_100", "stripe": "price_1"},
		 "grants": [{"currency": "gems", "amount": 100}], "value": 199},
		{"id": "skin", "kind": "non_consumable", "stores": {"apple": "com.example.skin"}, "grants": [{"item": "skin.a", "amount": 1}],
		 "refund_policy": "flag"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	sp := set.StoreProducts()
	p, ok := sp.ForStore("google", "gems_100")
	if !ok || p.ID != "gems.100" || p.Kind != ProductConsumable || p.Value != 199 || sp.PolicyFor(p) != RefundDebt {
		t.Errorf("gems.100: %+v %v", p, ok)
	}
	skin, _ := sp.Product("skin")
	if sp.PolicyFor(skin) != RefundFlag {
		t.Errorf("the product's own policy: %q", sp.PolicyFor(skin))
	}
	if _, ok := sp.ForStore("apple", "gems_100"); ok {
		t.Error("a product id is per store")
	}
	if got := len(sp.Products()); got != 2 {
		t.Errorf("%d products", got)
	}
	// No document: no products, and the safe default.
	plain, err := Load(map[string][]byte{NamespaceRules: []byte(storeRules)}, "r", "config")
	if err != nil {
		t.Fatal(err)
	}
	if plain.StoreProducts().RefundPolicy() != RefundFlag || len(plain.StoreProducts().Products()) != 0 {
		t.Error("an absent document")
	}
}

func TestStoreProductsRefusals(t *testing.T) {
	cases := map[string]string{
		"bad policy":       `{"refund_policy": "forgive", "products": []}`,
		"no store":         `{"products": [{"id": "a", "stores": {}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
		"no grants":        `{"products": [{"id": "a", "stores": {"apple": "x"}, "grants": []}]}`,
		"unknown cur":      `{"products": [{"id": "a", "stores": {"apple": "x"}, "grants": [{"currency": "gold", "amount": 1}]}]}`,
		"unknown item":     `{"products": [{"id": "a", "stores": {"apple": "x"}, "grants": [{"item": "nope", "amount": 1}]}]}`,
		"sku twice":        `{"products": [{"id": "a", "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 1}]}, {"id": "b", "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
		"id twice":         `{"products": [{"id": "a", "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 1}]}, {"id": "a", "stores": {"apple": "y"}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
		"negative value":   `{"products": [{"id": "a", "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 1}], "value": -1}]}`,
		"bad kind":         `{"products": [{"id": "a", "kind": "rental", "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
		"space in sku":     `{"products": [{"id": "a", "stores": {"apple": "x y"}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
		"bad store key":    `{"products": [{"id": "a", "stores": {"App Store": "x"}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
		"unknown field":    `{"products": [{"id": "a", "price": 1, "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
		"product policy":   `{"products": [{"id": "a", "refund_policy": "x", "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
		"zero amount":      `{"products": [{"id": "a", "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 0}]}]}`,
		"bad product id":   `{"products": [{"id": "A B", "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
		"long description": `{"products": [{"id": "a", "description": "` + strings.Repeat("x", 300) + `", "stores": {"apple": "x"}, "grants": [{"currency": "gems", "amount": 1}]}]}`,
	}
	for name, doc := range cases {
		if _, err := loadStore(t, doc); err == nil || !strings.Contains(err.Error(), "invalid economy rules") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
