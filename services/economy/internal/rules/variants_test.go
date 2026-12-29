package rules

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/experiment"
)

const variantRules = `{
  "currencies": ["coin", "gem"],
  "items": [{"id": "sword", "stackable": false}],
  "classes": {"small": [{"currency": "coin", "amount": 1}], "big": [{"currency": "coin", "amount": 5}]}
}`

const variantExperiments = `{"experiments": [{
  "id": "price_test", "salt": "price-test-salt",
  "variants": [{"id": "control", "weight": 5000}, {"id": "cheap", "weight": 5000}],
  "starts_at": "2026-12-01T00:00:00Z", "ends_at": "2026-12-29T00:00:00Z",
  "metrics": ["economy_spend"],
  "minimum_detectable_effect": {"metric": "economy_spend", "baseline": 10, "standard_deviation": 5, "absolute": 1},
  "targets": ["economy.shop:/offers"]
}]}`

const variantShop = `{"offers": [
  {"id": "gems.small", "cost": [{"currency": "coin", "amount": 100}], "grants": [{"currency": "gem", "amount": 10}],
   "$experiment": "price_test",
   "$variants": {"cheap": {"cost": [{"currency": "coin", "amount": 80}]}}},
  {"id": "gems.big", "cost": [{"currency": "coin", "amount": 900}], "grants": [{"currency": "gem", "amount": 100}]}
]}`

const variantTasks = `{"tracks": [
  {"id": "daily.win", "counter": "battle.win", "term": {"kind": "daily"},
   "steps": [{"target": 1, "class": "small"}, {"target": 3, "class": "small"}],
   "$experiment": "price_test",
   "$variants": {"cheap": {"steps": [{"target": 1, "class": "big"}, {"target": 3, "class": "small"}]}}}
]}`

func loadVariantSet(t *testing.T, shop, tasks, experiments string) (*Set, error) {
	t.Helper()
	docs := map[string][]byte{NamespaceRules: []byte(variantRules)}
	if shop != "" {
		docs[NamespaceShop] = []byte(shop)
	}
	if tasks != "" {
		docs[NamespaceTasks] = []byte(tasks)
	}
	if experiments != "" {
		docs[NamespaceExperiments] = []byte(experiments)
	}
	return Load(docs, "7", "config")
}

// playerIn finds a player id whose bucket puts them in variant of the test experiment.
func playerIn(t *testing.T, set *Set, variant string) string {
	t.Helper()
	d, _ := set.experiments.Find("price_test")
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		if experiment.Assign(d, id) == variant {
			return id
		}
	}
	t.Fatalf("no player in %s", variant)
	return ""
}

// TestPriceResolvesOnTheServerFromTheAssignment: a player in the cheap variant is charged the
// cheap price and sees it on the shelf; a control player and everyone outside the window pay the
// price as written; an offer that is not a variant point is the same for all.
func TestPriceResolvesOnTheServerFromTheAssignment(t *testing.T) {
	set, err := loadVariantSet(t, variantShop, variantTasks, variantExperiments)
	if err != nil {
		t.Fatal(err)
	}
	during := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	after := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	cheap, control := playerIn(t, set, "cheap"), playerIn(t, set, "control")

	for _, tt := range []struct {
		player  string
		at      time.Time
		price   int64
		variant string
	}{
		{cheap, during, 80, "cheap"},
		{control, during, 100, ""},
		{cheap, after, 100, ""},
	} {
		o, v, ok := set.OfferFor("gems.small", Viewer{PlayerID: tt.player, Now: tt.at})
		if !ok || o.Cost[0].Amount != tt.price || v != tt.variant || o.Experiment != "" || o.Variants != nil {
			t.Errorf("OfferFor(%s, %v) = %+v variant %q, want price %d variant %q and no markers", tt.player, tt.at, o, v, tt.price, tt.variant)
		}
		if got := o.Grants[0].Amount; got != 10 {
			t.Errorf("grants changed to %d; the variant changes only the cost", got)
		}
	}
	shelf := set.PlayerOffers(Viewer{PlayerID: cheap, Now: during})
	if len(shelf) != 2 || shelf[1].ID != "gems.small" || shelf[1].Cost[0].Amount != 80 || shelf[0].Cost[0].Amount != 900 {
		t.Errorf("PlayerOffers = %+v", shelf)
	}
	// The offer as written is the control's.
	if o, _ := set.Offer("gems.small"); o.Cost[0].Amount != 100 {
		t.Errorf("Offer = %+v, want the written price", o)
	}

	// A track step pays the variant's reward class; targets do not move.
	tr, _ := set.TrackFor("daily.win", Viewer{PlayerID: cheap, Now: during})
	if tr.Steps[0].Class != "big" || tr.Steps[0].Target != 1 {
		t.Errorf("cheap player's track = %+v, want step 0 paying big", tr.Steps)
	}
	tr, _ = set.TrackFor("daily.win", Viewer{PlayerID: control, Now: during})
	if tr.Steps[0].Class != "small" {
		t.Errorf("control player's track = %+v", tr.Steps)
	}
}

func TestVariantPointsAreValidatedLikeTheirOffer(t *testing.T) {
	for _, tt := range []struct {
		name, shop, tasks, experiments, want string
	}{
		{"unknown experiment", strings.Replace(variantShop, `"price_test"`, `"nope"`, 1), "", variantExperiments, `names experiment "nope"`},
		{"unknown variant", strings.Replace(variantShop, `"cheap": {`, `"dear": {`, 1), "", variantExperiments, `lists variant "dear"`},
		{"no definitions", variantShop, "", "", `names experiment "price_test", which the release does not define`},
		{"unreadable definitions", variantShop, "", `{"experiments": 3}`, "cannot be read"},
		{"a variant price that is no price", strings.Replace(variantShop, `"amount": 80`, `"amount": -80`, 1), "", variantExperiments, "variant cheap"},
		{"a variant field that may not vary", strings.Replace(variantShop, `{"cost": [{"currency": "coin", "amount": 80}]}`, `{"window": {}}`, 1), "", variantExperiments, "unknown field"},
		{"a variant moves a target", "", strings.Replace(variantTasks, `[{"target": 1, "class": "big"}`, `[{"target": 2, "class": "big"}`, 1), variantExperiments, "keeps the track's target"},
		{"a variant pays an unknown class", "", strings.Replace(variantTasks, `"class": "big"`, `"class": "huge"`, 1), variantExperiments, `unknown reward class "huge"`},
	} {
		if _, err := loadVariantSet(t, tt.shop, tt.tasks, tt.experiments); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: Load = %v, want an error containing %q", tt.name, err, tt.want)
		}
	}
}

// TestOddsAreNeverVariants: the rule Config enforces on a draft holds again at load, so a
// release that somehow carries a variant point in a gacha pool, the trust policy or the reward
// classes is refused whole.
func TestOddsAreNeverVariants(t *testing.T) {
	point := `"$experiment": "price_test", "$variants": {"cheap": {"weight": 1}}`
	for ns, doc := range map[string]string{
		NamespaceGacha:         `{"pools": [{"id": "p", ` + point + `}]}`,
		NamespaceTrust:         `{` + point + `}`,
		NamespaceRules:         `{"currencies": ["coin"], "classes": {"small": {` + point + `}}}`,
		NamespaceStoreProducts: `{"products": [{"id": "gems", ` + point + `}]}`,
	} {
		docs := map[string][]byte{NamespaceRules: []byte(variantRules), NamespaceExperiments: []byte(variantExperiments)}
		docs[ns] = []byte(doc)
		_, err := Load(docs, "7", "config")
		if err == nil || !strings.Contains(err.Error(), "a variant point at") || !strings.Contains(err.Error(), "may not vary") {
			t.Errorf("%s: Load = %v, want the variant point refused", ns, err)
		}
	}
}

// TestConditionalExperimentsResolveFromSessionsEnrollment: an experiment with an eligibility
// expression is decided by Session; the economy charges the variant Session enrolled the player in,
// and the values as written to a player it did not enrol or when it cannot be asked.
func TestConditionalExperimentsResolveFromSessionsEnrollment(t *testing.T) {
	exps := strings.Replace(variantExperiments, `"targets"`, `"eligibility": "player.days_since_signup < 1", "targets"`, 1)
	set, err := loadVariantSet(t, variantShop, "", exps)
	if err != nil {
		t.Fatal(err)
	}
	during := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	cheap := playerIn(t, set, "cheap")
	for _, tt := range []struct {
		name     string
		enrolled func(string) string
		price    int64
	}{
		{"not asked", nil, 100},
		{"not enrolled", func(string) string { return "" }, 100},
		{"enrolled cheap", func(string) string { return "cheap" }, 80},
		{"a variant the experiment lacks", func(string) string { return "free" }, 100},
	} {
		o, _, _ := set.OfferFor("gems.small", Viewer{PlayerID: cheap, Now: during, Enrolled: tt.enrolled})
		if o.Cost[0].Amount != tt.price {
			t.Errorf("%s: price %d, want %d", tt.name, o.Cost[0].Amount, tt.price)
		}
	}
	if !set.Conditional("price_test") {
		t.Error("Conditional(price_test) = false")
	}
}
