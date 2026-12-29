package rules

import (
	"fmt"
	"strings"
	"testing"
)

// The copy_currency duplicate policy: a duplicate grants one copy item and pays currency. These
// tests load whole documents, so they exercise the strict decoder as well as the validation.

const copyRules = `{
  "currencies": ["coin", "ticket", "force"],
  "items": [
    {"id": "gem:1", "stackable": false},
    {"id": "gem:2", "stackable": false},
    {"id": "frag", "stackable": true},
    {"id": "gem_copy:1", "stackable": true, "max_stack": 99},
    {"id": "gem_copy:2", "stackable": true, "max_stack": 99},
    {"id": "gem_whole:1", "stackable": false},
    {"id": "gem_whole:2", "stackable": false}
  ],
  "classes": {"seed": [{"currency": "ticket", "amount": 1}]},
  "ceilings": []
}`

// copyPool is one pool over gem:1, gem:2 and the stackable frag, with the duplicates object and
// the cost given.
func copyPool(cost, duplicates string) string {
	return fmt.Sprintf(`{"pools": [{"id": "p", "cost": [%s],
	  "entries": [{"item": "gem:1", "weight": 1, "rarity": "r"}, {"item": "gem:2", "weight": 1, "rarity": "r"},
	              {"item": "frag", "weight": 1, "rarity": "r"}],
	  "pity": {}, "duplicates": %s, "window": {}}]}`, cost, duplicates)
}

func loadCopy(gacha, shop string) (*Set, error) {
	docs := map[string][]byte{NamespaceRules: []byte(copyRules), NamespaceGacha: []byte(gacha)}
	if shop != "" {
		docs[NamespaceShop] = []byte(shop)
	}
	return Load(docs, "r", "config")
}

const ticketCost = `{"currency": "ticket", "amount": 1}`

func TestPoolCopyCurrencyLoadsAndResolvesItsCopyPerEntry(t *testing.T) {
	set, err := loadCopy(copyPool(ticketCost,
		`{"policy": "copy_currency", "currency": "force", "amount": 50, "copy_item": "gem_copy:{id}"}`), "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	p, ok := set.Pool("p")
	if !ok {
		t.Fatal("pool p is missing")
	}
	if p.Duplicates.Policy != DuplicateCopyCurrency || !p.Duplicates.Pays() {
		t.Fatalf("duplicates = %+v, want copy_currency that pays", p.Duplicates)
	}
	for drawn, want := range map[string]string{"gem:1": "gem_copy:1", "gem:2": "gem_copy:2", "plain": "gem_copy:plain"} {
		if got := p.Duplicates.CopyItemFor(drawn); got != want {
			t.Errorf("CopyItemFor(%q) = %q, want %q", drawn, got, want)
		}
	}
	// A literal copy_item is the same item whatever was drawn; an absent one is the drawn item.
	if got := (Duplicates{CopyItem: "frag"}).CopyItemFor("gem:1"); got != "frag" {
		t.Errorf("literal copy_item resolved to %q", got)
	}
	if got := (Duplicates{}).CopyItemFor("gem:1"); got != "gem:1" {
		t.Errorf("absent copy_item resolved to %q, want the drawn item", got)
	}
}

func TestPoolCopyCurrencyLiteralCopyItemLoads(t *testing.T) {
	if _, err := loadCopy(copyPool(ticketCost,
		`{"policy": "copy_currency", "currency": "force", "amount": 5, "copy_item": "frag"}`), ""); err != nil {
		t.Fatalf("a literal stackable copy_item was refused: %v", err)
	}
}

func TestPoolCopyCurrencyValidation(t *testing.T) {
	cases := []struct {
		name, cost, duplicates, want string
	}{
		{"unknown currency", ticketCost,
			`{"policy": "copy_currency", "currency": "dust", "amount": 5, "copy_item": "gem_copy:{id}"}`,
			`converts duplicates to unknown currency "dust"`},
		{"zero amount", ticketCost,
			`{"policy": "copy_currency", "currency": "force", "amount": 0, "copy_item": "gem_copy:{id}"}`,
			"the amount must be positive"},
		{"negative amount", ticketCost,
			`{"policy": "copy_currency", "currency": "force", "amount": -3, "copy_item": "gem_copy:{id}"}`,
			"the amount must be positive"},
		{"refund is the cost currency", `{"currency": "force", "amount": 1}`,
			`{"policy": "copy_currency", "currency": "force", "amount": 5, "copy_item": "gem_copy:{id}"}`,
			"that is a loop, not a conversion"},
		{"copy is not declared", ticketCost,
			`{"policy": "copy_currency", "currency": "force", "amount": 5, "copy_item": "gem_dup:{id}"}`,
			`the copy "gem_dup:1", which is not a declared item`},
		{"copy is a possession", ticketCost,
			`{"policy": "copy_currency", "currency": "force", "amount": 5, "copy_item": "gem_whole:{id}"}`,
			"which is not stackable"},
		{"absent copy_item defaults to the possession itself", ticketCost,
			`{"policy": "copy_currency", "currency": "force", "amount": 5}`,
			`the copy "gem:1", which is not stackable`},
		{"copy is an item the pool costs", `{"item": "frag", "amount": 1}`,
			`{"policy": "copy_currency", "currency": "force", "amount": 5, "copy_item": "frag"}`,
			`the copy "frag", an item it costs`},
		{"copy_item under the currency policy", ticketCost,
			`{"policy": "currency", "currency": "force", "amount": 5, "copy_item": "gem_copy:{id}"}`,
			`names a copy_item under duplicate policy "currency"`},
		{"copy_item under ignore", ticketCost,
			`{"policy": "ignore", "copy_item": "gem_copy:{id}"}`,
			`names a copy_item under duplicate policy "ignore"`},
	}
	for _, tc := range cases {
		_, err := loadCopy(copyPool(tc.cost, tc.duplicates), "")
		if err == nil {
			t.Errorf("%s: accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want it to contain %q", tc.name, err, tc.want)
		}
	}
}

// TestCopyCurrencyRefundLoopThroughTheShopIsRefused: the pool costs ticket and refunds force; a shop
// offer that sells ticket for force closes ticket -> force -> ticket. The check is the one currency
// gets, so copy_currency must not slip past it.
func TestPoolCopyCurrencyRefundLoopThroughTheShopIsRefused(t *testing.T) {
	shop := `{"offers": [{"id": "o", "cost": [{"currency": "force", "amount": 100}],
	  "grants": [{"currency": "ticket", "amount": 1}], "limit": {"count": 0}, "window": {}}]}`
	for _, policy := range []string{
		`{"policy": "currency", "currency": "force", "amount": 50}`,
		`{"policy": "copy_currency", "currency": "force", "amount": 50, "copy_item": "gem_copy:{id}"}`,
	} {
		_, err := loadCopy(copyPool(ticketCost, policy), shop)
		if err == nil {
			t.Errorf("%s: a refund the shop buys back into the pool's cost was accepted", policy)
			continue
		}
		if !strings.Contains(err.Error(), "form a loop (force -> ticket -> force)") &&
			!strings.Contains(err.Error(), "form a loop (ticket -> force -> ticket)") {
			t.Errorf("%s: error %v, want it to name the force/ticket loop", policy, err)
		}
	}
	// The same shop selling something the pool does not cost is not a loop.
	harmless := `{"offers": [{"id": "o", "cost": [{"currency": "force", "amount": 100}],
	  "grants": [{"currency": "coin", "amount": 1}], "limit": {"count": 0}, "window": {}}]}`
	if _, err := loadCopy(copyPool(ticketCost,
		`{"policy": "copy_currency", "currency": "force", "amount": 50, "copy_item": "gem_copy:{id}"}`), harmless); err != nil {
		t.Errorf("force -> coin with the pool costing ticket was refused: %v", err)
	}
}

// TestExistingDuplicatePoliciesUnchanged: the three older policies load as they did, with no
// copy item, and only the paying one pays.
func TestPoolExistingDuplicatePoliciesUnchanged(t *testing.T) {
	for policy, pays := range map[string]bool{
		`{"policy": "currency", "currency": "force", "amount": 5}`: true,
		`{"policy": "reroll"}`: false,
		`{"policy": "ignore"}`: false,
		`{}`:                   false,
	} {
		set, err := loadCopy(copyPool(ticketCost, policy), "")
		if err != nil {
			t.Fatalf("%s: %v", policy, err)
		}
		p, _ := set.Pool("p")
		if p.Duplicates.Pays() != pays || p.Duplicates.CopyItem != "" {
			t.Errorf("%s: loaded as %+v", policy, p.Duplicates)
		}
	}
}
