package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// Auto-claimed steps (2026-11-04). A track with "auto_claim": true pays a step's reward class in the
// transaction of the report that reaches it. These tests hold the ledger to the five promises that
// make it safe to leave off the claim route: paid once, on crossing; a replay pays nothing; a
// multi-step crossing pays each step once; a refusal does not fail the report; and a track that
// does not say auto_claim behaves exactly as before.

const autoClaimRulesDoc = `{
  "currencies": ["coin"],
  "classes": {
    "small": [{"currency": "coin", "amount": 10}],
    "big":   [{"currency": "coin", "amount": 40}]
  },
  "ceilings": [
    {"faucet": "big", "currency": "coin", "amount": 60, "window": "24h"},
    {"faucet": "*", "currency": "coin", "amount": 100000, "window": "24h"}
  ]
}`

// autoClaimTracks are the tracks the tests pick from. Each test loads only the ones it is about, so
// one report is not also crossing another test's ladder.
var autoClaimTracks = map[string]string{
	"weekly_goal": `{"id": "weekly_goal", "on": "match_end", "when": {"field": "won", "eq": true},
     "measure": {"count": 1}, "auto_claim": true,
     "term": {"kind": "weekly"}, "steps": [{"target": 2, "class": "small"}]}`,
	"score_ladder": `{"id": "score_ladder", "on": "match_end", "measure": {"sum": "score"}, "auto_claim": true,
     "term": {"kind": "lifetime"},
     "steps": [{"target": 5, "class": "small"}, {"target": 10, "class": "small"}, {"target": 20, "class": "big"}]}`,
	"plain_ladder": `{"id": "plain_ladder", "on": "match_end", "measure": {"sum": "score"},
     "term": {"kind": "lifetime"}, "steps": [{"target": 5, "class": "small"}]}`,
	"capped": `{"id": "capped", "on": "match_end", "when": {"field": "won", "eq": true},
     "measure": {"count": 1}, "auto_claim": true,
     "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "big"}, {"target": 2, "class": "big"}]}`,
	"wins": `{"id": "wins", "counter": "match.win", "auto_claim": true,
     "term": {"kind": "lifetime"}, "steps": [{"target": 2, "class": "small"}]}`,
	"peak": `{"id": "peak", "counter": "match.run", "counter_mode": "gauge", "auto_claim": true,
     "term": {"kind": "lifetime"}, "steps": [{"target": 3, "class": "small"}]}`,
}

// autoClaimDoc builds a tasks document from the named tracks.
func autoClaimDoc(names ...string) string {
	doc := `{"facts": {"match_end": {"fields": {"won": "boolean", "score": "integer"}}}, "tracks": [`
	for i, n := range names {
		if i > 0 {
			doc += ","
		}
		doc += autoClaimTracks[n]
	}
	return doc + "]}"
}

type autoRecorder struct {
	mu   sync.Mutex
	seen map[string]int
}

func (r *autoRecorder) EntryAppended(string)              {}
func (r *autoRecorder) Grant(string)                      {}
func (r *autoRecorder) Insufficient(string)               {}
func (r *autoRecorder) EntitlementTrigger(string, string) {}
func (r *autoRecorder) AutoClaim(result, code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string]int{}
	}
	r.seen[result+"/"+code]++
}

type autoFixture struct {
	db     *store.DB
	ctx    context.Context
	ledger *store.Ledger
	rec    *autoRecorder
	now    time.Time
}

func newAutoClaim(t *testing.T, tasks string) *autoFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules: []byte(autoClaimRulesDoc),
		rules.NamespaceTasks: []byte(tasks),
	}, "1", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	f := &autoFixture{db: db, ctx: ctx, rec: &autoRecorder{}, now: time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)}
	f.ledger = store.NewLedger(db, func() *rules.Set { return set }, f.rec).
		WithClock(func() time.Time { return f.now })
	return f
}

func (f *autoFixture) coin(t *testing.T, player uuid.UUID) int64 {
	t.Helper()
	var out int64
	err := f.db.Pool.QueryRow(f.ctx, `
		SELECT COALESCE(SUM(b.balance), 0)
		FROM ledger_account a JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid AND a.currency = 'coin'`,
		player.String()).Scan(&out)
	if err != nil {
		t.Fatalf("read balance: %v", err)
	}
	return out
}

func (f *autoFixture) claimRows(t *testing.T, player uuid.UUID, trackID string) int {
	t.Helper()
	var n int
	if err := f.db.Pool.QueryRow(f.ctx,
		`SELECT count(*) FROM progress_claim WHERE player_id = $1::uuid AND track_id = $2`,
		player.String(), trackID).Scan(&n); err != nil {
		t.Fatalf("count claims: %v", err)
	}
	return n
}

func (f *autoFixture) report(t *testing.T, player uuid.UUID, key string, won bool, score int) ledger.FactResult {
	t.Helper()
	wonJSON, _ := json.Marshal(won)
	scoreJSON, _ := json.Marshal(score)
	res, err := f.ledger.ReportFact(f.ctx, ledger.FactRequest{
		PlayerID: player, Fact: "match_end", Key: key, Reason: "test",
		Fields: map[string]json.RawMessage{"won": wonJSON, "score": scoreJSON},
	})
	if err != nil {
		t.Fatalf("report %s: %v", key, err)
	}
	return res
}

func claimsOf(res ledger.FactResult, trackID string) []ledger.AutoClaimOutcome {
	var out []ledger.AutoClaimOutcome
	for _, c := range res.AutoClaims {
		if c.TrackID == trackID {
			out = append(out, c)
		}
	}
	return out
}

// TestAutoClaimPaysOnceOnCrossing: nothing is paid below the target, the report that reaches it
// pays, the step is recorded as claimed, and a player claim then finds nothing to take.
func TestAutoClaimPaysOnceOnCrossing(t *testing.T) {
	f := newAutoClaim(t, autoClaimDoc("weekly_goal"))
	player := uuid.New()

	// A loss does not match the track's condition and the first win is below the target.
	f.report(t, player, "m1", false, 0)
	first := f.report(t, player, "m2", true, 0)
	if got := claimsOf(first, "weekly_goal"); len(got) != 0 {
		t.Fatalf("below the target: auto claims %+v", got)
	}
	if got := f.coin(t, player); got != 0 {
		t.Fatalf("coin below the target = %d, want 0", got)
	}

	second := f.report(t, player, "m3", true, 0)
	got := claimsOf(second, "weekly_goal")
	if len(got) != 1 || got[0].Result != ledger.AutoClaimPaid || got[0].Step != 0 || got[0].Class != "small" ||
		len(got[0].Balances) != 1 || got[0].Balances[0].Balance != 10 {
		t.Fatalf("crossing: auto claims %+v, want one paid small step", got)
	}
	if bal := f.coin(t, player); bal != 10 {
		t.Fatalf("coin after crossing = %d, want 10", bal)
	}

	// The step is recorded exactly as a player claim records it.
	var class string
	var target int64
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT class, step_target FROM progress_claim WHERE player_id = $1::uuid AND track_id = 'weekly_goal'`,
		player.String()).Scan(&class, &target); err != nil || class != "small" || target != 2 {
		t.Fatalf("claim row = %q/%d err %v", class, target, err)
	}
	states, err := f.ledger.Tasks(f.ctx, player)
	if err != nil {
		t.Fatalf("Tasks: %v", err)
	}
	state := track(t, states, "weekly_goal")
	if !state.Steps[0].Claimed || state.Steps[0].Claimable || !state.AutoClaim {
		t.Fatalf("weekly_goal state = %+v, want the step claimed and auto_claim shown", state)
	}
	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "weekly_goal", Key: "late"}); !errors.Is(err, ledger.ErrTrackNotClaimable) {
		t.Fatalf("a player claim after the auto claim = %v, want ErrTrackNotClaimable", err)
	}

	// A third win moves the value past the target and pays nothing more.
	f.report(t, player, "m4", true, 0)
	if bal := f.coin(t, player); bal != 10 {
		t.Fatalf("coin after a further report = %d, want 10", bal)
	}
	if n := f.rec.seen["claimed/"]; n != 1 {
		t.Errorf("claimed metric = %d, want 1 (%v)", n, f.rec.seen)
	}
}

// TestAutoClaimReplayPaysNothing: the report's key covers the payment, so a replay answers the stored
// result and moves neither the counter nor the balance.
func TestAutoClaimReplayPaysNothing(t *testing.T) {
	f := newAutoClaim(t, autoClaimDoc("weekly_goal"))
	player := uuid.New()
	f.report(t, player, "m1", true, 0)
	original := f.report(t, player, "m2", true, 0)
	replay := f.report(t, player, "m2", true, 0)
	if !replay.Replayed {
		t.Fatal("the second m2 was not a replay")
	}
	if len(replay.AutoClaims) != len(original.AutoClaims) || len(replay.AutoClaims) != 1 {
		t.Fatalf("replay auto claims = %+v, original %+v", replay.AutoClaims, original.AutoClaims)
	}
	if bal := f.coin(t, player); bal != 10 {
		t.Fatalf("coin after a replay = %d, want 10", bal)
	}
	if n := f.claimRows(t, player, "weekly_goal"); n != 1 {
		t.Fatalf("claim rows = %d, want 1", n)
	}
}

// TestAutoClaimMultiStepCrossingPaysEachOnce: one report that jumps over two targets pays both, and
// the next report pays only the step it newly reaches.
func TestAutoClaimMultiStepCrossingPaysEachOnce(t *testing.T) {
	f := newAutoClaim(t, autoClaimDoc("score_ladder"))
	player := uuid.New()

	res := f.report(t, player, "m1", false, 12)
	got := claimsOf(res, "score_ladder")
	if len(got) != 2 || got[0].Step != 0 || got[1].Step != 1 || got[0].Result != ledger.AutoClaimPaid || got[1].Result != ledger.AutoClaimPaid {
		t.Fatalf("jump to 12: %+v, want steps 0 and 1 paid", got)
	}
	if bal := f.coin(t, player); bal != 20 {
		t.Fatalf("coin after the jump = %d, want 20", bal)
	}
	res = f.report(t, player, "m2", false, 1)
	if got := claimsOf(res, "score_ladder"); len(got) != 0 {
		t.Fatalf("no new step reached, got %+v", got)
	}
	res = f.report(t, player, "m3", false, 7)
	if got := claimsOf(res, "score_ladder"); len(got) != 1 || got[0].Step != 2 {
		t.Fatalf("reaching 20: %+v, want only step 2", got)
	}
	if bal := f.coin(t, player); bal != 60 {
		t.Fatalf("coin = %d, want 60", bal)
	}
	if n := f.claimRows(t, player, "score_ladder"); n != 3 {
		t.Fatalf("claim rows = %d, want 3", n)
	}
}

// TestAutoClaimRefusalDoesNotFailTheReport: a ceiling refuses the second payout of the big class.
// The report is recorded, the refusal is in the answer and the metric, nothing is recorded as claimed,
// and the player can still claim the step.
func TestAutoClaimRefusalDoesNotFailTheReport(t *testing.T) {
	f := newAutoClaim(t, autoClaimDoc("capped", "weekly_goal"))
	player := uuid.New()

	first := f.report(t, player, "m1", true, 0)
	if got := claimsOf(first, "capped"); len(got) != 1 || got[0].Result != ledger.AutoClaimPaid {
		t.Fatalf("first win: %+v, want one paid step", got)
	}
	// 40 paid already; another 40 passes the ceiling of 60.
	second := f.report(t, player, "m2", true, 0)
	got := claimsOf(second, "capped")
	if len(got) != 1 || got[0].Result != ledger.AutoClaimRefused || got[0].Code != "budget_exceeded" || got[0].Step != 1 {
		t.Fatalf("second win: %+v, want step 1 refused as budget_exceeded", got)
	}
	if n := f.claimRows(t, player, "capped"); n != 1 {
		t.Fatalf("claim rows = %d, want 1: the refused step must not be recorded", n)
	}
	if bal := f.coin(t, player); bal != 50 {
		t.Fatalf("coin = %d, want 50 (one big step and the weekly one)", bal)
	}
	if f.rec.seen["refused/budget_exceeded"] != 1 {
		t.Errorf("metric = %v, want one refused/budget_exceeded", f.rec.seen)
	}
	// The win itself counted.
	states, err := f.ledger.Tasks(f.ctx, player)
	if err != nil {
		t.Fatalf("Tasks: %v", err)
	}
	state := track(t, states, "capped")
	if state.Value != 2 || state.Steps[1].Claimed || !state.Steps[1].Claimable {
		t.Fatalf("capped state = %+v, want value 2 and step 1 claimable", state)
	}
	// Other tracks in the same report were unaffected.
	if track(t, states, "weekly_goal").Value != 2 {
		t.Errorf("weekly_goal did not count the refused report")
	}
	// The player's own claim meets the same ceiling, so it is refused there too.
	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "capped", Key: "c"}); !errors.Is(err, ledger.ErrBudgetExceeded) {
		t.Fatalf("player claim = %v, want ErrBudgetExceeded", err)
	}
}

// TestAutoClaimAbsentIsUnchanged: a track that does not say auto_claim pays nothing on a report.
func TestAutoClaimAbsentIsUnchanged(t *testing.T) {
	f := newAutoClaim(t, autoClaimDoc("plain_ladder"))
	player := uuid.New()
	res := f.report(t, player, "m1", false, 5)
	if got := claimsOf(res, "plain_ladder"); len(got) != 0 {
		t.Fatalf("plain ladder auto claims: %+v", got)
	}
	if n := f.claimRows(t, player, "plain_ladder"); n != 0 {
		t.Fatalf("plain ladder claim rows = %d, want 0", n)
	}
	states, _ := f.ledger.Tasks(f.ctx, player)
	plain := track(t, states, "plain_ladder")
	if plain.AutoClaim || !plain.Steps[0].Claimable {
		t.Fatalf("plain_ladder = %+v, want claimable and not auto_claim", plain)
	}
	body, _ := json.Marshal(plain)
	if string(body) != "" && json.Valid(body) && containsKey(body, "auto_claim") {
		t.Fatalf("plain track state carries auto_claim: %s", body)
	}
}

func containsKey(body []byte, key string) bool {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(body, &m)
	_, ok := m[key]
	return ok
}

// TestAutoClaimOnProgressAndGauge: the counter routes pay too.
func TestAutoClaimOnProgressAndGauge(t *testing.T) {
	f := newAutoClaim(t, autoClaimDoc("wins", "peak"))
	player := uuid.New()

	res, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{PlayerID: player, Counter: "match.win", Delta: 1, Key: "p1", Reason: "test"})
	if err != nil || len(res.AutoClaims) != 0 {
		t.Fatalf("progress 1: %v %+v", err, res.AutoClaims)
	}
	res, err = f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{PlayerID: player, Counter: "match.win", Delta: 1, Key: "p2", Reason: "test"})
	if err != nil || len(res.AutoClaims) != 1 || res.AutoClaims[0].TrackID != "wins" {
		t.Fatalf("progress 2: %v %+v", err, res.AutoClaims)
	}
	if bal := f.coin(t, player); bal != 10 {
		t.Fatalf("coin after progress = %d, want 10", bal)
	}
	replay, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{PlayerID: player, Counter: "match.win", Delta: 1, Key: "p2", Reason: "test"})
	if err != nil || !replay.Replayed || f.coin(t, player) != 10 {
		t.Fatalf("progress replay: %v %+v coin %d", err, replay, f.coin(t, player))
	}

	for i, v := range []int64{1, 2} {
		g, err := f.ledger.SetGauge(f.ctx, ledger.GaugeRequest{PlayerID: player, Counter: "match.run", Value: v, Key: "g" + string(rune('a'+i)), Reason: "test"})
		if err != nil || len(g.AutoClaims) != 0 {
			t.Fatalf("gauge %d: %v %+v", v, err, g.AutoClaims)
		}
	}
	g, err := f.ledger.SetGauge(f.ctx, ledger.GaugeRequest{PlayerID: player, Counter: "match.run", Value: 3, Key: "gc", Reason: "test"})
	if err != nil || len(g.AutoClaims) != 1 || g.AutoClaims[0].TrackID != "peak" {
		t.Fatalf("gauge 3: %v %+v", err, g.AutoClaims)
	}
	// The streak falls and rises again: the peak was claimed once.
	for i, v := range []int64{0, 3} {
		if _, err := f.ledger.SetGauge(f.ctx, ledger.GaugeRequest{PlayerID: player, Counter: "match.run", Value: v, Key: "h" + string(rune('a'+i)), Reason: "test"}); err != nil {
			t.Fatalf("gauge: %v", err)
		}
	}
	if bal := f.coin(t, player); bal != 20 {
		t.Fatalf("coin = %d, want 20 (one win step, one streak step)", bal)
	}
}
