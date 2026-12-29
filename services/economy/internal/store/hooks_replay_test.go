package store_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

var hookKey = []byte("an-economy-hook-key-of-32-bytes!")

// hookStudio is a studio's service: it checks the signature as the documentation says, then answers.
type hookStudio struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  int
	answer string
}

func newHookStudio(t *testing.T) *hookStudio {
	h := &hookStudio{answer: `{"decision":"allow"}`}
	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := hooks.Verify(hookKey, r.Header.Get(hooks.HeaderTimestamp), r.Header.Get(hooks.HeaderSignature), body, time.Now(), 5*time.Minute); err != nil {
			t.Errorf("studio: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.mu.Lock()
		h.calls++
		answer := h.answer
		h.mu.Unlock()
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hookStudio) set(answer string) {
	h.mu.Lock()
	h.answer = answer
	h.mu.Unlock()
}

// hookFixture is newRich with an economy.hooks document binding the studio and a runner over the
// database's hook store.
type hookFixture struct {
	*richFixture
	studio *hookStudio
	hooks  *store.HookStore
	set    *rules.Set
}

func newHookFixture(t *testing.T, hooksDoc string, tasks string) *hookFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	studio := newHookStudio(t)
	docs := map[string][]byte{
		rules.NamespaceRules: []byte(testRulesDoc),
		rules.NamespaceShop:  []byte(testShopDoc),
		rules.NamespaceGacha: []byte(testGachaDoc),
		rules.NamespaceTasks: []byte(tasks),
		rules.NamespaceHooks: []byte(strings.ReplaceAll(hooksDoc, "STUDIO", studio.srv.URL)),
	}
	set, err := rules.Load(docs, "42", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	f := &hookFixture{richFixture: &richFixture{db: db, ctx: ctx, set: set, now: time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)},
		studio: studio, hooks: store.NewHookStore(db), set: set}
	f.ledger = store.NewLedger(db, func() *rules.Set { return f.set }, nil).
		WithClock(func() time.Time { return f.now }).
		WithHooks(&hooks.Runner{Client: studio.srv.Client(), Store: f.hooks,
			Secrets: func(string) ([]byte, error) { return hookKey, nil }})
	return f
}

const grantGuard = `{"hooks": [{"name": "guard", "point": "before_grant", "url": "STUDIO/grant", "secret": "guard",
  "on_error": "block", "match": ["milestone.b", "match.default"]}]}`

// TestGrantHookAllowDenyModifyThroughTheLedger: the decision is applied through the ledger, a modify
// only lowers, a refusal writes nothing, and a retry of the same key reuses the decision.
func TestGrantHookAllowDenyModifyThroughTheLedger(t *testing.T) {
	f := newHookFixture(t, grantGuard, testTasksDoc)
	player := uuid.New()

	f.studio.set(`{"decision":"modify","reason":"new player","grants":[{"currency":"coin","amount":200},{"item":"item:1001","amount":1}]}`)
	res, err := f.grantClass(t, player, "milestone.b", "g1")
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if got := f.balance(t, player, "coin"); got != 200 {
		t.Errorf("coin = %d, want the hook's 200 instead of the class's 500", got)
	}
	if res.Class != "milestone.b" || f.itemQty(t, player, "item:1001") != 1 {
		t.Errorf("result %+v, item qty %d", res, f.itemQty(t, player, "item:1001"))
	}
	// The retry is a replay of the stored result, and the studio is not asked again.
	if _, err := f.grantClass(t, player, "milestone.b", "g1"); err != nil {
		t.Fatal(err)
	}
	if f.studio.calls != 1 {
		t.Errorf("studio called %d times for one key", f.studio.calls)
	}

	// A modify that raises is out of bounds: the guard is fail closed, so nothing moves.
	f.studio.set(`{"decision":"modify","grants":[{"currency":"coin","amount":100000}]}`)
	if _, err := f.grantClass(t, player, "match.default", "g2"); !errors.Is(err, hooks.ErrUnavailable) {
		t.Errorf("raise: err = %v, want hook_unavailable", err)
	}
	f.studio.set(`{"decision":"deny","reason":"suspicious"}`)
	if _, err := f.grantClass(t, player, "match.default", "g3"); !errors.Is(err, hooks.ErrDenied) {
		t.Errorf("deny: err = %v", err)
	}
	if got := f.balance(t, player, "coin"); got != 200 {
		t.Errorf("coin after two refusals = %d, want 200", got)
	}
	// A class outside the match list never reaches the studio.
	calls := f.studio.calls
	if _, err := f.grantClass(t, player, "mission.small", "g4"); err != nil || f.studio.calls != calls {
		t.Errorf("unmatched class: err %v, calls %d -> %d", err, calls, f.studio.calls)
	}

	// The kill switch: switched off, the deny is not asked and the class pays in full.
	if _, err := f.hooks.SetSwitch(f.ctx, "guard", true, "studio outage", "staff-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.grantClass(t, player, "match.default", "g5"); err != nil {
		t.Errorf("switched-off hook still decided: %v", err)
	}
	if got := f.balance(t, player, "coin"); got != 200+10+100 {
		t.Errorf("coin = %d, want 310", got)
	}

	runs, err := f.hooks.Runs(f.ctx, "guard", 10)
	if err != nil {
		t.Fatal(err)
	}
	statuses := []string{}
	for _, r := range runs {
		statuses = append(statuses, r.Status+"/"+r.Applied)
		if r.InputSHA256 == "" || r.PlayerID != player {
			t.Errorf("run without its input hash or player: %+v", r)
		}
	}
	// Runs a few microseconds apart can share a timestamp on a coarse clock, so compare as a set.
	sort.Strings(statuses)
	want := "disabled/allow error/deny ok/deny ok/modify reused/modify"
	if strings.Join(statuses, " ") != want {
		t.Errorf("audit = %v\nwant %s", statuses, want)
	}
}

// TestGrantHookCannotBypassCeilings: a lowered grant still meets every ceiling.
func TestGrantHookCannotBypassCeilings(t *testing.T) {
	f := newHookFixture(t, grantGuard, testTasksDoc)
	player := uuid.New()
	f.studio.set(`{"decision":"allow"}`)
	// 1000 grants of 100 coin reach the 100000 wildcard ceiling; seed it close with a staff-free path.
	if _, err := f.db.Pool.Exec(f.ctx, `INSERT INTO ledger_budget (id, player_id, currency, faucet, amount)
		VALUES ($1::uuid, $2::uuid, 'coin', 'match.default', 99950)`, uuid.New().String(), player.String()); err != nil {
		t.Fatalf("seed the budget: %v", err)
	}
	f.studio.set(`{"decision":"modify","grants":[{"currency":"coin","amount":60}]}`)
	if _, err := f.grantClass(t, player, "match.default", "c1"); !errors.Is(err, ledger.ErrBudgetExceeded) {
		t.Errorf("a lowered grant over the ceiling: err = %v, want budget_exceeded", err)
	}
}

// TestPurchaseAndMatchHooks: before_purchase can refuse a purchase; after_match_result can lower a
// player's lines, and the recorded request is still the server's report.
func TestPurchaseAndMatchHooks(t *testing.T) {
	f := newHookFixture(t, `{"hooks": [
	  {"name": "shop", "point": "before_purchase", "url": "STUDIO/shop", "secret": "s", "on_error": "allow"},
	  {"name": "results", "point": "after_match_result", "url": "STUDIO/match", "secret": "s", "on_error": "allow"}]}`, testTasksDoc)
	player := uuid.New()
	f.seed(t, player, 3)
	f.studio.set(`{"decision":"deny","reason":"spending limit"}`)
	_, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{PlayerID: player, OfferID: "ticket.single", Quantity: 1, Key: "p1"})
	if !errors.Is(err, hooks.ErrDenied) || f.balance(t, player, "coin") != 300 {
		t.Errorf("purchase: err %v, coin %d", err, f.balance(t, player, "coin"))
	}

	match := uuid.New()
	if err := f.db.ObserveMatch(f.ctx, store.MatchClaim{MatchID: match, PlayerID: player, Source: "test", Origin: "dedicated"}); err != nil {
		t.Fatalf("ObserveMatch: %v", err)
	}
	f.studio.set(`{"decision":"modify","lines":[{"class":"match.default","count":1}]}`)
	res, err := f.ledger.ReportMatch(f.ctx, ledger.MatchReportRequest{MatchID: match,
		Players: []ledger.MatchReportPlayer{{PlayerID: player, Rewards: []ledger.MatchReportLine{{Class: "match.default", Count: 2}, {Class: "mission.small", Count: 1}}}}})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if res.Players[0].Status != ledger.ReportApplied || f.balance(t, player, "coin") != 300+100 {
		t.Errorf("match result: %+v coin %d, want one match.default (the hook dropped the rest)", res.Players[0], f.balance(t, player, "coin"))
	}
	var requested string
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT requested::text FROM match_report WHERE match_id = $1::uuid`, match.String()).Scan(&requested); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(requested, `"count": 2`) && !strings.Contains(requested, `"count":2`) {
		t.Errorf("recorded request = %s, want the server's report (count 2), not the hook's answer", requested)
	}
}

// TestReplayShowsTheDraftsEffect: recorded facts, grants and match reports, replayed against a draft
// that changes a condition into an expression, a formula and a class amount.
func TestReplayShowsTheDraftsEffect(t *testing.T) {
	tasks := `{"facts": {"match.ended": {"fields": {"won": "boolean", "score": "integer"}}},
	  "tracks": [{"id": "wins", "on": "match.ended", "when": {"field": "won", "eq": true},
	    "term": {"kind": "lifetime"}, "steps": [{"target": 5, "class": "mission.small"}]}]}`
	f := newHookFixture(t, grantGuard, tasks)
	player := uuid.New()
	f.studio.set(`{"decision":"modify","grants":[{"currency":"coin","amount":50}]}`)
	if _, err := f.grantClass(t, player, "match.default", "r1"); err != nil {
		t.Fatal(err)
	}
	for i, fields := range []string{`{"won": true, "score": 50}`, `{"won": true, "score": 500}`, `{"won": false, "score": 900}`} {
		var raw map[string]json.RawMessage
		_ = json.Unmarshal([]byte(fields), &raw)
		if _, err := f.ledger.ReportFact(f.ctx, ledger.FactRequest{PlayerID: player, Fact: "match.ended", Fields: raw,
			Key: "fact-" + string(rune('a'+i)), Reason: "test"}); err != nil {
			t.Fatalf("fact %d: %v", i, err)
		}
	}

	draftTasks := strings.Replace(tasks, `"when": {"field": "won", "eq": true}`,
		`"when": {"expr": "fact.won && fact.score >= 100"}, "measure": {"expr": "fact.score / 100"}`, 1)
	draftRules := strings.Replace(testRulesDoc, `"match.default": [{"currency": "coin", "amount": 100}]`,
		`"match.default": [{"currency": "coin", "amount": 40}]`, 1)
	f.now = time.Now()
	res, err := f.ledger.Replay(f.ctx, store.ReplayRequest{
		Draft: map[string]json.RawMessage{rules.NamespaceTasks: json.RawMessage(draftTasks), rules.NamespaceRules: json.RawMessage(draftRules)},
		Since: time.Now().Add(-time.Hour)})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(res.Problems) > 0 {
		t.Fatalf("problems: %v", res.Problems)
	}
	totals := map[string]store.ReplayTotal{}
	for _, tt := range res.Totals {
		totals[tt.Unit] = tt
	}
	// Two wins count 2 under the running rules; the draft counts only the 500-point win, as 5.
	if w := totals["progress:wins"]; w.Current != 2 || w.Draft != 5 || w.Delta != 3 {
		t.Errorf("progress:wins = %+v", w)
	}
	// The recorded hook decision (modify to 50) is applied to both sides, bounded by each side's
	// own class: 50 now, 40 in the draft.
	if c := totals["coin"]; c.Current != 50 || c.Draft != 40 {
		t.Errorf("coin = %+v", c)
	}
	if res.Records["fact"] != 3 || res.Records["grant"] != 1 || res.HooksApplied != 1 || res.HooksStubbed != 0 {
		t.Errorf("records %v, hooks applied %d stubbed %d", res.Records, res.HooksApplied, res.HooksStubbed)
	}
	// The loss counts nowhere under either set, so it is not a change.
	if res.Changed != 3 || len(res.Changes) != 3 {
		t.Errorf("changed = %d (%d listed), want 3: %+v", res.Changed, len(res.Changes), res.Changes)
	}

	// A draft the economy would refuse is the answer, with nothing replayed.
	bad, err := f.ledger.Replay(f.ctx, store.ReplayRequest{Draft: map[string]json.RawMessage{
		rules.NamespaceTasks: json.RawMessage(strings.Replace(draftTasks, "fact.score >= 100", "fact.nope", 1))}})
	if err != nil || len(bad.Problems) != 1 || !strings.Contains(bad.Problems[0], "fact.nope") || len(bad.Totals) != 0 {
		t.Errorf("bad draft: %+v %v", bad, err)
	}
	if _, err := f.ledger.Replay(f.ctx, store.ReplayRequest{Draft: map[string]json.RawMessage{"session.rules": json.RawMessage(`{}`)}}); !errors.Is(err, ledger.ErrInvalidRequest) {
		t.Errorf("unknown namespace: %v", err)
	}
}
