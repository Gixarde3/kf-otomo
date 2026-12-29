package store_test

import (
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// Design 32 R0: the match report, the economy.trust limits and the reward budget, against the real
// database. The adversarial cases are the point: a replayed report, a report for a match nobody
// observed, an oversize one, a budget run dry, and the same report sent by many callers at once.

const trustTestRules = `{
  "currencies": ["coin"],
  "items": [
    {"id": "essence_a", "stackable": true, "max_stack": 999},
    {"id": "essence_b", "stackable": true, "max_stack": 999},
    {"id": "spell:1", "stackable": false}
  ],
  "classes": {
    "mission.single": [{"item": "essence_a", "amount": 15}],
    "mission.pair":   [{"item": "essence_a", "amount": 5}, {"item": "essence_b", "amount": 5}],
    "loot.a":         [{"item": "essence_a", "amount": 1}],
    "loot.b":         [{"item": "essence_b", "amount": 1}],
    "extra.kit":      [{"item": "essence_b", "amount": 500}],
    "bonus.a":        [{"item": "essence_a", "amount": 60}],
    "starter.kit":    [{"item": "spell:1", "amount": 1}],
    "match.default":  [{"currency": "coin", "amount": 100}],
    "gold.bar":       [{"currency": "coin", "amount": 400}]
  },
  "ceilings": [{"faucet": "*", "currency": "coin", "amount": 1000, "window": "24h"}]
}`

// enforce: the limits bind. Numbers are small on purpose so a test can reach each.
const trustEnforceDoc = `{
  "mode": "enforce",
  "classes": {
    "mission.single": {"max_per_match": 1},
    "mission.pair":   {"max_per_match": 1},
    "loot.a":         {"max_per_match": 30},
    "loot.b":         {"max_per_match": 30},
    "gold.bar":       {"max_per_match": 5},
    "match.default":  {"max_per_match": 1, "grant_route": true},
    "starter.kit":    {"grant_route": true},
    "bonus.a":        {"grant_route": true}
  },
  "match": {"max_classes": 3, "max_units": {"item:essence_a": 40}},
  "budgets": [
    {"unit": "item:essence_a", "amount": 100, "window": "24h"},
    {"unit": "matches", "amount": 3, "window": "24h"},
    {"tier": "*", "unit": "item:essence_b", "amount": 50, "window": "24h"}
  ]
}`

// trustRecorder records the metric calls the ledger makes, safely under concurrency.
type trustRecorder struct {
	mu         sync.Mutex
	violations map[string]int
	reports    map[string]int
}

func newTrustRecorder() *trustRecorder {
	return &trustRecorder{violations: map[string]int{}, reports: map[string]int{}}
}
func (r *trustRecorder) EntryAppended(string)              {}
func (r *trustRecorder) Grant(string)                      {}
func (r *trustRecorder) Insufficient(string)               {}
func (r *trustRecorder) EntitlementTrigger(string, string) {}
func (r *trustRecorder) TrustViolation(route, check, mode string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.violations[route+"/"+check+"/"+mode]++
}
func (r *trustRecorder) MatchReport(result string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports[result]++
}
func (r *trustRecorder) violation(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.violations[key]
}

func newTrustEcon(t testing.TB, trustDoc string) (*econ, *trustRecorder) {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	docs := map[string][]byte{rules.NamespaceRules: []byte(trustTestRules)}
	if trustDoc != "" {
		docs[rules.NamespaceTrust] = []byte(trustDoc)
	}
	set, err := rules.Load(docs, "1", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	rec := newTrustRecorder()
	return &econ{db: db, ctx: ctx, ledger: store.NewLedger(db, func() *rules.Set { return set }, rec)}, rec
}

func (e *econ) observe(t testing.TB, match, player uuid.UUID, origin string) {
	t.Helper()
	if err := e.db.ObserveMatch(e.ctx, store.MatchClaim{MatchID: match, PlayerID: player, Source: "test", Origin: origin}); err != nil {
		t.Fatalf("ObserveMatch: %v", err)
	}
}

func (e *econ) held(t testing.TB, player uuid.UUID, item string) int64 {
	t.Helper()
	var n int64
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT COALESCE(sum(qty), 0)::bigint FROM inventory_item WHERE player_id = $1::uuid AND item_id = $2`,
		player.String(), item).Scan(&n); err != nil {
		t.Fatalf("held: %v", err)
	}
	return n
}

func (e *econ) budgetUsed(t testing.TB, player uuid.UUID, unit string) int64 {
	t.Helper()
	return e.count(t, `SELECT COALESCE(sum(amount), 0)::bigint FROM reward_budget WHERE player_id = $1::uuid AND unit = $2`, player.String(), unit)
}

func report(match uuid.UUID, player uuid.UUID, lines ...ledger.MatchReportLine) ledger.MatchReportRequest {
	return ledger.MatchReportRequest{MatchID: match, Players: []ledger.MatchReportPlayer{{PlayerID: player, Rewards: lines}}}
}

func line(class string, n int64) ledger.MatchReportLine {
	return ledger.MatchReportLine{Class: class, Count: n}
}

func newID() uuid.UUID { return uuid.New() }

func one(t testing.TB, res ledger.MatchReportResult, err error) ledger.MatchReportPlayerResult {
	t.Helper()
	if err != nil {
		t.Fatalf("ReportMatch: %v", err)
	}
	if len(res.Players) != 1 {
		t.Fatalf("players = %d, want 1", len(res.Players))
	}
	return res.Players[0]
}

func lineOf(t testing.TB, r ledger.MatchReportPlayerResult, class string) ledger.MatchReportLineResult {
	t.Helper()
	for _, l := range r.Rewards {
		if l.Class == class {
			return l
		}
	}
	t.Fatalf("no result line for %s in %+v", class, r.Rewards)
	return ledger.MatchReportLineResult{}
}

// A report pays once. The same body again answers the stored result and moves nothing; a different
// body for the same match is refused rather than paid on top.
func TestMatchReportPaysOnceAndReplays(t *testing.T) {
	e, _ := newTrustEcon(t, trustEnforceDoc)
	player, match := newID(), newID()
	e.observe(t, match, player, "")

	req := report(match, player, line("mission.single", 1), line("loot.a", 10), line("match.default", 1))
	first := e.rep(t, req)
	if first.Status != ledger.ReportApplied || first.Replayed {
		t.Fatalf("first = %+v, want applied and not replayed", first)
	}
	if got := e.held(t, player, "essence_a"); got != 25 {
		t.Fatalf("essence_a = %d, want 15 + 10", got)
	}
	if got := e.balance(t, player, "coin"); got != 100 {
		t.Fatalf("coin = %d, want 100", got)
	}

	again := e.rep(t, req)
	if !again.Replayed || again.Status != ledger.ReportApplied {
		t.Fatalf("replay = %+v, want replayed", again)
	}
	if e.held(t, player, "essence_a") != 25 || e.balance(t, player, "coin") != 100 {
		t.Fatal("a replay moved value")
	}

	// A different body under the same match: the stored key is spent, so it is refused.
	bigger := e.rep(t, report(match, player, line("loot.a", 30)))
	if bigger.Status != ledger.ReportRefused || bigger.Code != "idempotency_key_reused" || bigger.Retryable {
		t.Fatalf("changed body = %+v, want refused idempotency_key_reused", bigger)
	}
	if e.held(t, player, "essence_a") != 25 {
		t.Fatal("a changed body paid on top of the first report")
	}
	if n := e.count(t, `SELECT count(*) FROM match_report`); n != 1 {
		t.Fatalf("match_report rows = %d, want 1", n)
	}
	e.assertLedgerSound(t, "after replay")
}

// A match paid through /loot cannot be paid again through a report, and the other way round: the
// two share the match id as their key.
func TestMatchReportAndLootShareTheKey(t *testing.T) {
	e, _ := newTrustEcon(t, trustEnforceDoc)
	player, match := newID(), newID()
	e.observe(t, match, player, "")
	if _, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: player, Key: match.String(), Op: ledger.OpLoot,
		Reason: "match_reward", Ref: match.String(), Class: "match.default", MatchID: match}); err != nil {
		t.Fatalf("loot: %v", err)
	}
	got := e.rep(t, report(match, player, line("loot.a", 5)))
	if got.Status != ledger.ReportRefused || got.Code != "idempotency_key_reused" {
		t.Fatalf("report after loot = %+v, want refused idempotency_key_reused", got)
	}
	if e.held(t, player, "essence_a") != 0 {
		t.Fatal("a match was paid by both /loot and a report")
	}
}

// T1: a report for a match the platform never recorded pays nothing in enforce, writes nothing
// (so the key is not burned), and is retryable; once the matchmaker's record exists it pays.
func TestMatchReportForAnUnobservedMatch(t *testing.T) {
	e, rec := newTrustEcon(t, trustEnforceDoc)
	player, match := newID(), newID()

	got := e.rep(t, report(match, player, line("loot.a", 5)))
	if got.Status != ledger.ReportRefused || got.Code != "match_not_observed" || !got.Retryable {
		t.Fatalf("unobserved = %+v, want refused, retryable match_not_observed", got)
	}
	if e.held(t, player, "essence_a") != 0 || e.count(t, `SELECT count(*) FROM idempotency`) != 0 || e.count(t, `SELECT count(*) FROM match_report`) != 0 {
		t.Fatal("a refused report left rows behind")
	}
	if rec.violation("match_report/match_not_observed/enforce") != 1 {
		t.Errorf("violations = %v", rec.violations)
	}

	// Another player's observation is not this player's.
	e.observe(t, match, newID(), "")
	if got := e.rep(t, report(match, player, line("loot.a", 5))); got.Status != ledger.ReportRefused {
		t.Fatalf("a report paid on someone else's observation: %+v", got)
	}

	e.observe(t, match, player, "")
	if got := e.rep(t, report(match, player, line("loot.a", 5))); got.Status != ledger.ReportApplied {
		t.Fatalf("retry after observation = %+v, want applied", got)
	}
	if e.held(t, player, "essence_a") != 5 {
		t.Fatal("the retry did not pay")
	}
}

// In observe the same report pays and the would-be refusal is only counted.
func TestMatchReportObserveModeCountsAndPays(t *testing.T) {
	doc := `{"mode":"observe","classes":{"loot.a":{"max_per_match":30}},"budgets":[{"unit":"item:essence_a","amount":10,"window":"24h"}]}`
	e, rec := newTrustEcon(t, doc)
	player, match := newID(), newID()

	got := e.rep(t, report(match, player, line("loot.a", 500), line("extra.kit", 1)))
	if got.Status != ledger.ReportApplied {
		t.Fatalf("observe = %+v", got)
	}
	if e.held(t, player, "essence_a") != 500 || e.held(t, player, "essence_b") != 500 {
		t.Fatalf("observe must pay what was asked: a=%d b=%d", e.held(t, player, "essence_a"), e.held(t, player, "essence_b"))
	}
	for _, key := range []string{
		"match_report/match_not_observed/observe", "match_report/class_count/observe",
		"match_report/class_unlisted/observe", "match_report/budget_item/observe",
	} {
		if rec.violation(key) == 0 {
			t.Errorf("no %s violation counted; got %v", key, rec.violations)
		}
	}
	if len(got.Violations) == 0 {
		t.Error("the stored result should list the violations")
	}
	// Usage is recorded in observe, so enforce starts from honest history.
	if e.budgetUsed(t, player, "item:essence_a") != 500 {
		t.Errorf("budget rows in observe = %d, want 500", e.budgetUsed(t, player, "item:essence_a"))
	}
}

// A p2p-origin match pays nothing through R0, in either mode.
func TestMatchReportRefusesP2POrigin(t *testing.T) {
	for _, doc := range []string{trustEnforceDoc, `{"mode":"observe"}`, ""} {
		e, _ := newTrustEcon(t, doc)
		player, match := newID(), newID()
		e.observe(t, match, player, "p2p_host")
		got := e.rep(t, report(match, player, line("loot.a", 1)))
		if got.Status != ledger.ReportRefused || got.Code != "origin_not_supported" || got.Retryable {
			t.Fatalf("p2p = %+v, want refused origin_not_supported", got)
		}
		if e.held(t, player, "essence_a") != 0 {
			t.Fatal("a p2p_host match paid")
		}
	}
}

// Oversize rewards are clamped line by line; the first limit that cut a line is named.
func TestMatchReportClampsOversizeRewards(t *testing.T) {
	e, _ := newTrustEcon(t, trustEnforceDoc)
	player, match := newID(), newID()
	e.observe(t, match, player, "")

	// loot.a 999 -> class cap 30; mission.single 1; together 45 > the 40 cap on essence_a, so the
	// pickups (the smaller payout) give way: 30 -> 25. extra.kit is not listed: dropped.
	got := e.rep(t, report(match, player, line("loot.a", 999), line("mission.single", 1), line("extra.kit", 1)))
	if g := lineOf(t, got, "loot.a"); g.Paid != 25 || g.Outcome != ledger.LineClamped {
		t.Errorf("loot.a = %+v, want 25 clamped", g)
	}
	if g := lineOf(t, got, "mission.single"); g.Paid != 1 || g.Outcome != ledger.LinePaid {
		t.Errorf("mission.single = %+v, want paid", g)
	}
	if g := lineOf(t, got, "extra.kit"); g.Paid != 0 || g.Outcome != ledger.LineDropped || g.Reason != "class_unlisted" {
		t.Errorf("extra.kit = %+v, want dropped class_unlisted", g)
	}
	if e.held(t, player, "essence_a") != 40 || e.held(t, player, "essence_b") != 0 {
		t.Fatalf("held a=%d b=%d, want 40 and 0", e.held(t, player, "essence_a"), e.held(t, player, "essence_b"))
	}
}

func TestMatchReportMaxClasses(t *testing.T) {
	e, _ := newTrustEcon(t, trustEnforceDoc)
	player, match := newID(), newID()
	e.observe(t, match, player, "")
	got := e.rep(t, report(match, player,
		line("loot.a", 1), line("loot.b", 1), line("mission.pair", 1), line("mission.single", 1)))
	paid := 0
	for _, l := range got.Rewards {
		if l.Paid > 0 {
			paid++
		}
	}
	if paid != 3 {
		t.Fatalf("classes paid = %d, want 3 (match.max_classes): %+v", paid, got.Rewards)
	}
	if g := lineOf(t, got, "mission.single"); g.Reason != "max_classes" || g.Paid != 0 {
		t.Errorf("last class = %+v, want dropped max_classes", g)
	}
}

// A budget runs dry: later matches are clamped, then dropped, and the budget rows never exceed it.
func TestMatchReportBudgetExhaustion(t *testing.T) {
	e, rec := newTrustEcon(t, trustEnforceDoc)
	player := newID()
	paid := []int64{}
	for i := 0; i < 5; i++ {
		match := newID()
		e.observe(t, match, player, "")
		got := e.rep(t, report(match, player, line("loot.a", 30), line("mission.single", 1)))
		var total int64
		for _, l := range got.Rewards {
			if l.Class == "loot.a" {
				total += l.Paid
			} else {
				total += l.Paid * 15
			}
		}
		paid = append(paid, total)
	}
	// match 1: 30 + 15 = 45 -> capped to 40 by max_units. match 2: 40. match 3: 100 - 80 = 20 left.
	// matches 4 and 5: the 3-matches budget is spent, so everything is dropped.
	want := []int64{40, 40, 20, 0, 0}
	for i := range want {
		if paid[i] != want[i] {
			t.Errorf("match %d paid %d, want %d (all: %v)", i+1, paid[i], want[i], paid)
		}
	}
	if got := e.held(t, player, "essence_a"); got != 100 {
		t.Errorf("essence_a = %d, want exactly the 100 budget", got)
	}
	if got := e.budgetUsed(t, player, "item:essence_a"); got != 100 {
		t.Errorf("budget rows = %d, want 100", got)
	}
	if got := e.budgetUsed(t, player, "matches"); got != 3 {
		t.Errorf("matches rows = %d, want 3", got)
	}
	if rec.violation("match_report/budget_item/enforce") == 0 || rec.violation("match_report/budget_matches/enforce") == 0 {
		t.Errorf("budget refusals not counted: %v", rec.violations)
	}
	// The wildcard budget on essence_b (50 for every tier) binds too: two pair bundles of 5 are
	// fine, a 30-count of loot.b is cut to what is left.
	m := newID()
	other := newID()
	e.observe(t, m, other, "")
	got := e.rep(t, report(m, other, line("loot.b", 30)))
	if got.Rewards[0].Paid != 30 {
		t.Fatalf("loot.b first = %+v", got.Rewards[0])
	}
	m2 := newID()
	e.observe(t, m2, other, "")
	got = e.rep(t, report(m2, other, line("loot.b", 30)))
	if got.Rewards[0].Paid != 20 || got.Rewards[0].Reason != "budget" {
		t.Fatalf("loot.b second = %+v, want 20 by budget", got.Rewards[0])
	}
}

// /grants obeys the same document: a match reward is refused there in enforce, a grant_route class
// is paid, and the grant route spends the same reward budget the reports do.
func TestGrantsObeyTrustInEnforce(t *testing.T) {
	e, rec := newTrustEcon(t, trustEnforceDoc)
	player := newID()
	grant := func(key, class string) error {
		_, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: player, Key: key, Op: ledger.OpGrant, Reason: "t", Class: class, Gated: true})
		return err
	}
	// A match reward cannot be minted one unit at a time under keys the caller composes.
	for i := 0; i < 3; i++ {
		if err := grant(fmt.Sprintf("loot:m:%d", i), "loot.a"); !errors.Is(err, ledger.ErrGrantRouteClosed) {
			t.Fatalf("grant of a match class = %v, want ErrGrantRouteClosed", err)
		}
	}
	if err := grant("kit", "starter.kit"); err != nil {
		t.Fatalf("grant_route class: %v", err)
	}
	// bonus.a is 60 essence_a; the budget is 100 per 24h.
	if err := grant("b1", "bonus.a"); err != nil {
		t.Fatalf("first bonus: %v", err)
	}
	if err := grant("b2", "bonus.a"); !errors.Is(err, ledger.ErrRewardBudgetExceeded) {
		t.Fatalf("second bonus = %v, want ErrRewardBudgetExceeded", err)
	}
	if e.held(t, player, "essence_a") != 60 {
		t.Fatalf("essence_a = %d, want 60", e.held(t, player, "essence_a"))
	}
	// The report route shares that budget: only 40 are left.
	match := newID()
	e.observe(t, match, player, "")
	got := e.rep(t, report(match, player, line("loot.a", 30), line("mission.single", 1)))
	var total int64
	for _, l := range got.Rewards {
		if l.Class == "loot.a" {
			total += l.Paid
		} else {
			total += l.Paid * 15
		}
	}
	if total != 40 || e.held(t, player, "essence_a") != 100 {
		t.Fatalf("report after grants paid %d, held %d; want 40 and 100", total, e.held(t, player, "essence_a"))
	}
	if rec.violation("grants/grant_route/enforce") != 3 || rec.violation("grants/budget_item/enforce") != 1 {
		t.Errorf("violations = %v", rec.violations)
	}
	// Ungated paths (entitlement claims, staff grants) are not subject to it.
	if _, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: player, Key: "staff", Op: ledger.OpGrant, Reason: "t", Class: "loot.a"}); err != nil {
		t.Fatalf("ungated grant: %v", err)
	}
}

// In observe, /grants of a match class passes and is counted as a would-be refusal.
func TestGrantsObserveModeCountsWouldBeRefusals(t *testing.T) {
	e, rec := newTrustEcon(t, `{"mode":"observe","budgets":[{"unit":"item:essence_a","amount":2,"window":"24h"}]}`)
	player := newID()
	for i := 0; i < 4; i++ {
		if _, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: player, Key: fmt.Sprintf("k%d", i), Op: ledger.OpGrant,
			Reason: "t", Class: "loot.a", Gated: true}); err != nil {
			t.Fatalf("observe must not refuse: %v", err)
		}
	}
	if e.held(t, player, "essence_a") != 4 {
		t.Fatal("observe changed what is paid")
	}
	if rec.violation("grants/grant_route/observe") != 4 || rec.violation("grants/budget_item/observe") != 2 {
		t.Errorf("violations = %v, want 4 grant_route and 2 budget_item", rec.violations)
	}
}

// No document: the pre-R0 economy. Reports pay as asked, grants are untouched, nothing is recorded.
func TestNoTrustDocumentChangesNothing(t *testing.T) {
	e, rec := newTrustEcon(t, "")
	player, match := newID(), newID()
	if _, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: player, Key: "g", Op: ledger.OpGrant, Reason: "t", Class: "loot.a", Gated: true}); err != nil {
		t.Fatalf("grant: %v", err)
	}
	e.observe(t, match, player, "")
	got := e.rep(t, report(match, player, line("loot.a", 200), line("starter.kit", 3)))
	if lineOf(t, got, "loot.a").Paid != 200 {
		t.Errorf("loot.a = %+v", lineOf(t, got, "loot.a"))
	}
	// A possession is never granted twice, whatever the count.
	if g := lineOf(t, got, "starter.kit"); g.Paid != 1 || g.Reason != "unique_item" {
		t.Errorf("starter.kit = %+v, want 1 by unique_item", g)
	}
	if e.count(t, `SELECT count(*) FROM reward_budget`) != 0 || len(rec.violations) != 0 {
		t.Errorf("an unconfigured trust recorded %v / %d rows", rec.violations, e.count(t, `SELECT count(*) FROM reward_budget`))
	}
}

// A stack never overflows: the line is clamped to the room, not refused with the rest of the report.
func TestMatchReportClampsToStackRoom(t *testing.T) {
	e, _ := newTrustEcon(t, "")
	player, match := newID(), newID()
	if _, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: player, Key: "pre", Op: ledger.OpGrant, Reason: "t", Class: "extra.kit"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1; i++ {
		if _, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: player, Key: "pre-a", Op: ledger.OpGrant, Reason: "t", Class: "bonus.a"}); err != nil {
			t.Fatal(err)
		}
	}
	e.observe(t, match, player, "")
	// essence_a: 60 held, room 939; loot.b: 500 held, room 499.
	got := e.rep(t, report(match, player, line("loot.b", 800), line("match.default", 1)))
	if g := lineOf(t, got, "loot.b"); g.Paid != 499 || g.Reason != "stack_full" || g.Outcome != ledger.LineClamped {
		t.Fatalf("loot.b = %+v, want 499 by stack_full", g)
	}
	if e.balance(t, player, "coin") != 100 {
		t.Fatal("the rest of the report was not paid")
	}
}

// T3 still binds inside a report: a line over a money ceiling is dropped without hurting the others.
func TestMatchReportMoneyCeilingDropsOnlyThatLine(t *testing.T) {
	e, _ := newTrustEcon(t, "")
	player, match := newID(), newID()
	e.observe(t, match, player, "")
	got := e.rep(t, report(match, player, line("gold.bar", 3), line("match.default", 1)))
	if g := lineOf(t, got, "gold.bar"); g.Paid != 0 || g.Reason != "money_ceiling" {
		t.Errorf("gold.bar = %+v, want dropped money_ceiling (1200 > 1000)", g)
	}
	if e.balance(t, player, "coin") != 100 {
		t.Errorf("coin = %d, want only match.default's 100", e.balance(t, player, "coin"))
	}
	e.assertLedgerSound(t, "after money ceiling")
}

func TestMatchReportRejectsMalformedBodies(t *testing.T) {
	e, _ := newTrustEcon(t, trustEnforceDoc)
	p, m := newID(), newID()
	cases := map[string]ledger.MatchReportRequest{
		"zero match":      report(uuid.Nil(), p, line("loot.a", 1)),
		"no players":      {MatchID: m},
		"zero count":      report(m, p, line("loot.a", 0)),
		"negative count":  report(m, p, line("loot.a", -4)),
		"duplicate class": report(m, p, line("loot.a", 1), line("loot.a", 2)),
		"huge count":      report(m, p, line("loot.a", ledger.MaxReportCount+1)),
		"duplicate player": {MatchID: m, Players: []ledger.MatchReportPlayer{
			{PlayerID: p, Rewards: []ledger.MatchReportLine{line("loot.a", 1)}}, {PlayerID: p, Rewards: []ledger.MatchReportLine{line("loot.b", 1)}}}},
	}
	for name, req := range cases {
		if _, err := e.ledger.ReportMatch(e.ctx, req); !errors.Is(err, ledger.ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
	if _, err := e.ledger.ReportMatch(e.ctx, report(m, p, line("not.a.class", 1))); !errors.Is(err, ledger.ErrUnknownRewardClass) {
		t.Errorf("unknown class: err = %v", err)
	}
	if e.count(t, `SELECT count(*) FROM idempotency`) != 0 {
		t.Error("a malformed report wrote rows")
	}
}

// One player's refusal does not hold back the others in the same report.
func TestMatchReportPlayersAreIndependent(t *testing.T) {
	e, _ := newTrustEcon(t, trustEnforceDoc)
	seen, unseen, match := newID(), newID(), newID()
	e.observe(t, match, seen, "")
	res, err := e.ledger.ReportMatch(e.ctx, ledger.MatchReportRequest{MatchID: match, Players: []ledger.MatchReportPlayer{
		{PlayerID: seen, Rewards: []ledger.MatchReportLine{line("loot.a", 7)}},
		{PlayerID: unseen, Rewards: []ledger.MatchReportLine{line("loot.a", 7)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Players[0].Status != ledger.ReportApplied || res.Players[1].Status != ledger.ReportRefused {
		t.Fatalf("statuses = %s, %s", res.Players[0].Status, res.Players[1].Status)
	}
	if res.Mode != "enforce" {
		t.Errorf("mode = %q", res.Mode)
	}
	if e.held(t, seen, "essence_a") != 7 || e.held(t, unseen, "essence_a") != 0 {
		t.Fatal("wrong player paid")
	}
}

// Concurrent duplicate reports for one (match, player): exactly one applies, every other answers
// the stored result, and the player is paid once. Run with -count=10.
func TestMatchReportConcurrentDuplicates(t *testing.T) {
	e, _ := newTrustEcon(t, trustEnforceDoc)
	player, match := newID(), newID()
	e.observe(t, match, player, "")
	req := report(match, player, line("mission.single", 1), line("loot.a", 20), line("match.default", 1))

	const callers = 12
	var wg sync.WaitGroup
	results := make([]ledger.MatchReportPlayerResult, callers)
	errs := make([]error, callers)
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			res, err := e.ledger.ReportMatch(e.ctx, req)
			errs[i] = err
			if err == nil {
				results[i] = res.Players[0]
			}
		}(i)
	}
	close(start)
	wg.Wait()

	applied := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if results[i].Status != ledger.ReportApplied {
			t.Fatalf("caller %d: %+v", i, results[i])
		}
		if !results[i].Replayed {
			applied++
		}
	}
	if applied != 1 {
		t.Fatalf("%d callers applied the report, want exactly 1", applied)
	}
	if e.held(t, player, "essence_a") != 35 || e.balance(t, player, "coin") != 100 {
		t.Fatalf("paid a=%d coin=%d, want 35 and 100 exactly once", e.held(t, player, "essence_a"), e.balance(t, player, "coin"))
	}
	if n := e.count(t, `SELECT count(*) FROM match_report`); n != 1 {
		t.Fatalf("match_report rows = %d", n)
	}
	e.assertLedgerSound(t, "after concurrent duplicates")
}

// Many different matches race for one player's budget: the sum paid never passes it, and what is
// paid is exactly what the budget rows say. This is the lock the budget check depends on.
func TestMatchReportConcurrentBudgetRace(t *testing.T) {
	doc := `{"mode":"enforce","classes":{"loot.a":{"max_per_match":30},"match.default":{"max_per_match":1}},
	  "budgets":[{"unit":"item:essence_a","amount":100,"window":"24h"}]}`
	e, _ := newTrustEcon(t, doc)
	player := newID()
	const matches = 14
	ids := make([]uuid.UUID, matches)
	for i := range ids {
		ids[i] = newID()
		e.observe(t, ids[i], player, "")
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, matches)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = e.ledger.ReportMatch(e.ctx, report(ids[i], player, line("loot.a", 30), line("match.default", 1)))
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("report %d: %v", i, err)
		}
	}
	if got := e.held(t, player, "essence_a"); got != 100 {
		t.Fatalf("essence_a = %d, want exactly the 100 budget (never more)", got)
	}
	if got := e.budgetUsed(t, player, "item:essence_a"); got != 100 {
		t.Fatalf("budget rows = %d, want 100", got)
	}
	e.assertLedgerSound(t, "after budget race")
}

// The ledger invariant under a random mix of reports, replays, grants and spends of several
// players, concurrently, with a budget: the money invariants hold, and no player ever holds more
// than the budget let through.
func TestMatchReportBudgetProperty(t *testing.T) {
	seed := time.Now().UnixNano()
	t.Logf("seed=%d", seed)
	doc := `{"mode":"enforce","classes":{"loot.a":{"max_per_match":30},"loot.b":{"max_per_match":30},"match.default":{"max_per_match":1,"grant_route":true},"gold.bar":{"max_per_match":2}},
	  "match":{"max_classes":3},
	  "budgets":[{"unit":"item:essence_a","amount":90,"window":"24h"},{"unit":"currency:coin","amount":600,"window":"24h"},{"unit":"matches","amount":6,"window":"24h"}]}`
	e, _ := newTrustEcon(t, doc)
	rng := rand.New(rand.NewSource(seed))
	players := make([]uuid.UUID, 5)
	for i := range players {
		players[i] = newID()
	}
	type op struct {
		player uuid.UUID
		match  uuid.UUID
		lines  []ledger.MatchReportLine
		grant  bool
	}
	var ops []op
	for i := 0; i < 120; i++ {
		p := players[rng.Intn(len(players))]
		m := newID()
		e.observe(t, m, p, "")
		o := op{player: p, match: m}
		classes := []string{"loot.a", "loot.b", "match.default", "gold.bar"}
		rng.Shuffle(len(classes), func(i, j int) { classes[i], classes[j] = classes[j], classes[i] })
		for _, c := range classes[:1+rng.Intn(len(classes))] {
			o.lines = append(o.lines, line(c, int64(1+rng.Intn(60))))
		}
		o.grant = rng.Intn(4) == 0
		ops = append(ops, o)
		if rng.Intn(5) == 0 {
			ops = append(ops, o) // a replay of the same report
		}
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, o := range ops {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, o op) {
			defer wg.Done()
			defer func() { <-sem }()
			if o.grant {
				_, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: o.player, Key: fmt.Sprintf("g-%d", i), Op: ledger.OpGrant,
					Reason: "t", Class: "match.default", Gated: true})
				if err != nil && !errors.Is(err, ledger.ErrRewardBudgetExceeded) && !errors.Is(err, ledger.ErrBudgetExceeded) {
					t.Errorf("grant: %v", err)
				}
				return
			}
			if _, err := e.ledger.ReportMatch(e.ctx, report(o.match, o.player, o.lines...)); err != nil {
				t.Errorf("report: %v", err)
			}
		}(i, o)
	}
	wg.Wait()

	for _, p := range players {
		if a := e.held(t, p, "essence_a"); a > 90 {
			t.Errorf("seed %d: player holds %d essence_a, budget 90", seed, a)
		}
		if a, b := e.held(t, p, "essence_a"), e.budgetUsed(t, p, "item:essence_a"); a != b {
			t.Errorf("seed %d: essence_a held %d != budget rows %d", seed, a, b)
		}
		if c := e.balance(t, p, "coin"); c > 600 {
			t.Errorf("seed %d: player holds %d coin, budget 600", seed, c)
		}
		if c, b := e.balance(t, p, "coin"), e.budgetUsed(t, p, "currency:coin"); c != b {
			t.Errorf("seed %d: coin balance %d != budget rows %d", seed, c, b)
		}
		if m := e.budgetUsed(t, p, "matches"); m > 6 {
			t.Errorf("seed %d: %d matches paid, budget 6", seed, m)
		}
	}
	if e.count(t, `SELECT count(*) FROM ledger_entry`) > 0 {
		e.assertLedgerSound(t, fmt.Sprintf("seed %d", seed))
	}
}

// rep reports one player's match and returns that player's result.
func (e *econ) rep(t testing.TB, req ledger.MatchReportRequest) ledger.MatchReportPlayerResult {
	t.Helper()
	res, err := e.ledger.ReportMatch(e.ctx, req)
	return one(t, res, err)
}
