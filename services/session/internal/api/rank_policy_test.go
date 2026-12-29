package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

const policyHandlerDoc = `{
  "rule_types": ["ranked", "casual"],
  "start_points": 1000, "floor": 0, "ceiling": 5000,
  "outcomes": {"win": 50, "loss": -20},
  "rules": {"casual": {"outcomes": {"win": 10}}},
  "tiers": [{"key": "bronze", "min_points": 0}, {"key": "silver", "min_points": 300}]
}`

func policyHandlers(t *testing.T, f RankStore) *Handlers {
	t.Helper()
	table, err := rank.Parse([]byte(policyHandlerDoc))
	if err != nil {
		t.Fatal(err)
	}
	return &Handlers{Ranks: f, RankRules: rank.Static{T: table}}
}

func postAward(h *Handlers, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/internal/session/rank/awards", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.AwardRankPoints(rec, req)
	return rec
}

// TestAwardOutcomeBecomesThePolicysDelta: the store is handed the delta the rule type's
// policy declares for the outcome, and the override's map is the one consulted.
func TestAwardOutcomeBecomesThePolicysDelta(t *testing.T) {
	f := &fakeRanks{rows: map[string]store.Rank{}, applied: true}
	h := policyHandlers(t, f)
	id := rankPlayer.String()

	for _, tc := range []struct {
		ruleType, outcome string
		delta             int
	}{{"ranked", "win", 50}, {"ranked", "loss", -20}, {"casual", "win", 10}} {
		rec := postAward(h, `{"player_id":"`+id+`","rule_type":"`+tc.ruleType+`","outcome":"`+tc.outcome+`","key":"k-`+tc.ruleType+tc.outcome+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", tc.ruleType, tc.outcome, rec.Code, rec.Body)
		}
		if got := f.awarded[len(f.awarded)-1]; got.Delta != tc.delta || got.RuleType != tc.ruleType {
			t.Errorf("%s %s asked the store for %+v, want delta %d", tc.ruleType, tc.outcome, got, tc.delta)
		}
		if !strings.Contains(rec.Body.String(), `"outcome":"`+tc.outcome+`"`) {
			t.Errorf("%s %s answered %s, want the outcome echoed", tc.ruleType, tc.outcome, rec.Body)
		}
	}
}

func TestAwardOutcomeAndDeltaRefusals(t *testing.T) {
	f := &fakeRanks{rows: map[string]store.Rank{}}
	h := policyHandlers(t, f)
	id := rankPlayer.String()
	head := `{"player_id":"` + id + `","rule_type":`

	for name, tc := range map[string]struct{ body, code string }{
		"both":                {head + `"ranked","delta":5,"outcome":"win","key":"k"}`, "validation_failed"},
		"neither":             {head + `"ranked","key":"k"}`, "validation_failed"},
		"undeclared":          {head + `"ranked","outcome":"forfeit","key":"k"}`, "unknown_outcome"},
		"declared elsewhere":  {head + `"casual","outcome":"loss","key":"k"}`, "unknown_outcome"},
		"outcome on bad type": {head + `"hardcore","outcome":"win","key":"k"}`, "unknown_rule_type"},
		"delta 0 is a delta":  {head + `"ranked","delta":0,"outcome":"win","key":"k"}`, "validation_failed"},
	} {
		rec := postAward(h, tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"`+tc.code+`"`) {
			t.Errorf("%s = %d %s, want 400 %s", name, rec.Code, rec.Body, tc.code)
		}
	}
	if len(f.awarded) != 0 {
		t.Errorf("%d refused awards reached the store", len(f.awarded))
	}

	// delta 0 on its own is still a valid award.
	if rec := postAward(h, head+`"ranked","delta":0,"key":"k"}`); rec.Code != http.StatusOK {
		t.Errorf("delta 0 = %d %s, want 200", rec.Code, rec.Body)
	}
}

// TestBoardQueryCarriesTheStart: the store is asked to place no-row players at the rule
// type's start, and `you` for an unlisted caller is the start, not zero.
func TestBoardQueryCarriesTheStart(t *testing.T) {
	f := &fakeRanks{standingErr: store.ErrRankBoardNotListed}
	h := policyHandlers(t, f)

	out := decodeBoard(t, doBoard(t, h, PlayerPrefix+"/rank/board?rule_type=ranked"))
	if f.boardQuery.StartPoints != 1000 {
		t.Errorf("the board query carried start %d, want 1000", f.boardQuery.StartPoints)
	}
	if out.You == nil || out.You.Position != 0 || out.You.Points != 1000 || out.You.Tier != "silver" {
		t.Errorf("you = %+v, want position 0 on the start, 1000, in silver", out.You)
	}
}

// TestBoardAsksTheStoreForTheStandingFromTheStart: a caller who is not on the page is placed
// by the store counting from the rule type's start, and its answer is what `you` says.
func TestBoardAsksTheStoreForTheStandingFromTheStart(t *testing.T) {
	f := &fakeRanks{standing: store.RankStanding{Points: 1000, Position: 4}}
	h := policyHandlers(t, f)
	out := decodeBoard(t, doBoard(t, h, PlayerPrefix+"/rank/board?rule_type=ranked"))
	if f.standingStart != 1000 || out.You.Position != 4 || out.You.Points != 1000 {
		t.Errorf("start %d, you %+v, want the store asked with 1000 and its answer used", f.standingStart, out.You)
	}
}

// TestReadViewsStartAtTheRuleTypesStart: a rule type with no row reads as its own start.
func TestReadViewsStartAtTheRuleTypesStart(t *testing.T) {
	table, err := rank.Parse([]byte(`{
	  "rule_types": ["ranked", "casual"], "start_points": 200, "floor": 200,
	  "rules": {"casual": {"start_points": 0, "floor": 0}},
	  "tiers": [{"key": "bronze", "min_points": 0}, {"key": "silver", "min_points": 250}]}`))
	if err != nil {
		t.Fatal(err)
	}
	views := rankViews(nil, table)
	if len(views) != 2 || views[0].Points != 200 || views[0].Tier != "bronze" || views[1].Points != 0 || views[0].UpdatedAt != nil {
		t.Errorf("views = %+v, want ranked at 200 and casual at 0", views)
	}
	if v := rankViewFor("ranked", &store.Rank{Points: 260}, table); v.Tier != "silver" {
		t.Errorf("260 is in %q, want silver", v.Tier)
	}
}
