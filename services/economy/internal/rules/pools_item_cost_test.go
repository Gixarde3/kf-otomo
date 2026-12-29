package rules

import (
	"strings"
	"testing"
	"time"
)

// itemCostSet declares one currency, two stackable items and one possession.
func itemCostSet() *Set {
	return &Set{
		known: map[string]bool{"gem": true, "ticket": true},
		items: map[string]Item{
			"token:1": {ID: "token:1", Stackable: true},
			"token:2": {ID: "token:2", Stackable: true},
			"item:1":  {ID: "item:1"},
			"item:2":  {ID: "item:2"},
		},
		pools: map[string]Pool{},
	}
}

func costDoc(cost ...Granted) gachaDocument {
	return gachaDocument{Pools: []Pool{{
		ID:      "pool.a",
		Cost:    cost,
		Entries: []Entry{{Item: "item:1", Weight: 1}},
	}}}
}

func TestPoolCostValidation(t *testing.T) {
	cases := []struct {
		name string
		cost []Granted
		ok   bool
	}{
		{"currency only", []Granted{{Currency: "gem", Amount: 3}}, true},
		{"item only", []Granted{{Item: "token:1", Amount: 2}}, true},
		{"mixed currency and item", []Granted{{Currency: "gem", Amount: 3}, {Item: "token:1", Amount: 2}}, true},
		{"two different items", []Granted{{Item: "token:1", Amount: 1}, {Item: "token:2", Amount: 1}}, true},
		{"undeclared item", []Granted{{Item: "token:9", Amount: 1}}, false},
		{"non-stackable item", []Granted{{Item: "item:2", Amount: 1}}, false},
		{"repeated item", []Granted{{Item: "token:1", Amount: 1}, {Item: "token:1", Amount: 2}}, false},
		{"repeated currency", []Granted{{Currency: "gem", Amount: 1}, {Currency: "gem", Amount: 2}}, false},
		{"zero item amount", []Granted{{Item: "token:1", Amount: 0}}, false},
		{"negative item amount", []Granted{{Item: "token:1", Amount: -1}}, false},
		{"undeclared currency", []Granted{{Currency: "dust", Amount: 1}}, false},
		{"both names on one entry", []Granted{{Currency: "gem", Item: "token:1", Amount: 1}}, false},
		{"neither name", []Granted{{Amount: 1}}, false},
	}
	for _, tc := range cases {
		problems := itemCostSet().loadGachaDocument(costDoc(tc.cost...))
		if tc.ok && len(problems) != 0 {
			t.Errorf("%s: unexpected problems %v", tc.name, problems)
		}
		if !tc.ok && (len(problems) != 1 || !strings.Contains(problems[0], "invalid cost")) {
			t.Errorf("%s: problems %v, want one invalid-cost problem", tc.name, problems)
		}
	}
}

// An offer's cost stays money only: an item cost there is still refused.
func TestOfferCostStillRefusesAnItem(t *testing.T) {
	if !itemCostSet().validateCost("offer x cost", []Granted{{Item: "token:1", Amount: 1}}) {
		t.Error("validateCost accepted an item cost for an offer")
	}
}

func matchPool(id string, cost []Granted, mutate func(*Pool)) Pool {
	p := Pool{ID: id, Cost: cost, Entries: []Entry{{Item: "item:1", Weight: 1}}, PaymentMatch: true}
	if mutate != nil {
		mutate(&p)
	}
	return p
}

func TestPaymentMatchRefusesTheSameCostTwice(t *testing.T) {
	set := itemCostSet()
	problems := set.loadGachaDocument(gachaDocument{Pools: []Pool{
		matchPool("pool.a", []Granted{{Currency: "gem", Amount: 1}, {Item: "token:1", Amount: 2}}, nil),
		// Same multiset, declared in the other order.
		matchPool("pool.b", []Granted{{Item: "token:1", Amount: 2}, {Currency: "gem", Amount: 1}}, nil),
	}})
	if len(problems) != 1 || !strings.Contains(problems[0], "same cost") {
		t.Fatalf("problems = %v, want one same-cost problem", problems)
	}
	if _, ok := set.Pool("pool.b"); ok {
		t.Error("the second pool with an identical cost was stored")
	}
}

func TestPaymentMatchAllowsSameCostWhenOnlyOneMatches(t *testing.T) {
	set := itemCostSet()
	cost := []Granted{{Currency: "gem", Amount: 1}}
	plain := matchPool("pool.b", cost, func(p *Pool) { p.PaymentMatch = false })
	problems := set.loadGachaDocument(gachaDocument{Pools: []Pool{matchPool("pool.a", cost, nil), plain}})
	if len(problems) != 0 {
		t.Fatalf("problems = %v, want none: only one of the two is payment_match", problems)
	}
}

func TestPaymentMatchRefusesABundleOrAMaxCount(t *testing.T) {
	cost := []Granted{{Currency: "gem", Amount: 1}}
	for name, mutate := range map[string]func(*Pool){
		"bundle":       func(p *Pool) { p.Bundle = &Bundle{Count: 5} },
		"max_count 2":  func(p *Pool) { p.MaxCount = 2 },
		"max_count 10": func(p *Pool) { p.MaxCount = 10 },
	} {
		problems := itemCostSet().loadGachaDocument(gachaDocument{Pools: []Pool{matchPool("pool.a", cost, mutate)}})
		if len(problems) != 1 || !strings.Contains(problems[0], "payment_match") {
			t.Errorf("%s: problems = %v, want one payment_match problem", name, problems)
		}
	}
	for name, mutate := range map[string]func(*Pool){
		"absent":      nil,
		"max_count 1": func(p *Pool) { p.MaxCount = 1 },
	} {
		if problems := itemCostSet().loadGachaDocument(gachaDocument{Pools: []Pool{matchPool("pool.a", cost, mutate)}}); len(problems) != 0 {
			t.Errorf("%s: problems = %v, want none", name, problems)
		}
	}
}

func TestPoolForPayment(t *testing.T) {
	set := itemCostSet()
	past := Window{End: time.Unix(1000, 0).UTC()}
	problems := set.loadGachaDocument(gachaDocument{Pools: []Pool{
		matchPool("pool.a", []Granted{{Currency: "gem", Amount: 1}, {Item: "token:1", Amount: 2}}, nil),
		matchPool("pool.closed", []Granted{{Item: "token:2", Amount: 1}}, func(p *Pool) { p.Window = past }),
		matchPool("pool.id-only", []Granted{{Currency: "ticket", Amount: 1}}, func(p *Pool) { p.PaymentMatch = false }),
	}})
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	now := time.Unix(5000, 0).UTC()
	if p, ok := set.PoolForPayment([]Granted{{Item: "token:1", Amount: 2}, {Currency: "gem", Amount: 1}}, now); !ok || p.ID != "pool.a" {
		t.Errorf("reordered payment = %v %v, want pool.a", p.ID, ok)
	}
	for name, pay := range map[string][]Granted{
		"extra entry":       {{Currency: "gem", Amount: 1}, {Item: "token:1", Amount: 2}, {Currency: "ticket", Amount: 1}},
		"missing entry":     {{Currency: "gem", Amount: 1}},
		"different amount":  {{Currency: "gem", Amount: 1}, {Item: "token:1", Amount: 3}},
		"closed window":     {{Item: "token:2", Amount: 1}},
		"not payment_match": {{Currency: "ticket", Amount: 1}},
		"empty":             nil,
	} {
		if p, ok := set.PoolForPayment(pay, now); ok {
			t.Errorf("%s matched %s", name, p.ID)
		}
	}
}

func TestListedDefaultsToTrue(t *testing.T) {
	f := false
	if !(Pool{}).IsListed() || (Pool{Listed: &f}).IsListed() {
		t.Error("IsListed: absent must be true and false must be false")
	}
}
