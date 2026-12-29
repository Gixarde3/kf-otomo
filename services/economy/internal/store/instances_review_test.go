package store_test

// What an independent review of the instanced-item work found, one test per finding: the copy
// limit must be an outcome and never a failure of unrelated work on every path that grants, a
// retry must be answered whatever the rules have become, the locks must be taken in one order,
// and a copy must stay upgradable when the declaration around it is retuned.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/instances"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

const reviewShopDoc = `{"offers": [
  {"id": "buy.fireball", "cost": [{"currency": "coin", "amount": 30}],
   "grants": [{"item": "spell.fireball", "amount": 1}], "limit": {"count": 0}, "window": {}}
]}`

const reviewTasksDoc = `{
  "facts": {"match_end": {"fields": {"won": "boolean", "score": "integer"}}},
  "tracks": [
    {"id": "auto", "on": "match_end", "measure": {"sum": "score"}, "auto_claim": true,
     "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "kit.and.coin"}]},
    {"id": "manual", "on": "match_end", "measure": {"sum": "score"},
     "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "kit.and.coin"}]}
  ]
}`

const reviewTrustDoc = `{
  "mode": "enforce",
  "classes": {
    "starter.kit": {"max_per_match": 2},
    "kit.and.coin": {"max_per_match": 2},
    "grant.kit": {"grant_route": true},
    "loot.resource.water_essence": {"max_per_match": 30}
  },
  "p2p_host": {
    "trust": "host",
    "settle_after": "0s",
    "facts": {"loot.pickup": {"class": "loot.resource.{resource}", "count": "amount", "max_count": 2, "max_per_match": 5}},
    "outcome": {"results": ["completed"], "classes_field": "reward_classes", "allowed_classes": ["starter.*"]}
  }
}`

// reviewDocs is the example release with what these tests need on top: a class that pays money
// beside a copy (so "nothing was written" can be seen in a balance), a shop offer and two tracks
// that grant a copy, an entitlement kind, and a pool that drops a copy or a plain stack.
func reviewDocs(t *testing.T, edit func(doc map[string]any)) map[string][]byte {
	t.Helper()
	read := func(file string) map[string]any {
		raw, err := os.ReadFile("../../testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	rulesDoc := read("economy.rules.json")
	classes := rulesDoc["classes"].(map[string]any)
	classes["coins"] = []any{map[string]any{"currency": "coin", "amount": 100}}
	classes["kit.and.coin"] = []any{map[string]any{"item": "spell.fireball", "amount": 1}, map[string]any{"currency": "coin", "amount": 5}}
	classes["grant.kit"] = classes["kit.and.coin"]
	rulesDoc["entitlements"] = map[string]any{"crate": map[string]any{
		"early_claim": map[string]any{"cost": []any{map[string]any{"currency": "coin", "amount": 10}}}}}
	if edit != nil {
		edit(rulesDoc)
	}
	gacha := read("economy.gacha.json")
	gacha["pools"] = append(gacha["pools"].([]any), map[string]any{
		"id": "mixed", "cost": []any{map[string]any{"currency": "coin", "amount": 1}},
		"entries": []any{map[string]any{"item": "spell.fireball", "weight": 1}, map[string]any{"item": "resource.fire_essence", "weight": 1}},
		"pity":    map[string]any{"after": 0}, "duplicates": map[string]any{"policy": "ignore"}, "window": map[string]any{}, "max_count": 2,
	})
	out := map[string][]byte{
		rules.NamespaceShop:  []byte(reviewShopDoc),
		rules.NamespaceTasks: []byte(reviewTasksDoc),
		rules.NamespaceTrust: []byte(reviewTrustDoc),
	}
	out[rules.NamespaceRules], _ = json.Marshal(rulesDoc)
	out[rules.NamespaceGacha], _ = json.Marshal(gacha)
	return out
}

type reviewEnv struct {
	*instanceEnv
	ent *store.Entitlements
	cur atomic.Pointer[rules.Set]
}

func loadReview(t *testing.T, release string, edit func(doc map[string]any)) *rules.Set {
	t.Helper()
	set, err := rules.Load(reviewDocs(t, edit), release, "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	return set
}

// newReviewEnv is a ledger over the review release whose rules a test can replace mid-flight.
func newReviewEnv(t *testing.T) *reviewEnv {
	t.Helper()
	db, ctx := reviewDB(t)
	e := &reviewEnv{}
	set := loadReview(t, "r42", nil)
	e.cur.Store(set)
	current := func() *rules.Set { return e.cur.Load() }
	l := store.NewLedger(db, current, nil)
	e.instanceEnv = &instanceEnv{db: db, ctx: ctx, l: l, set: set, p: uuid.New()}
	e.ent = store.NewEntitlements(db, current, l)
	return e
}

// scripted is a ledger on the rules in force now whose draws are a fixed sequence.
func (e *reviewEnv) scripted(t *testing.T, values ...int64) *store.Ledger {
	t.Helper()
	var mu sync.Mutex
	i := 0
	return store.NewLedger(e.db, func() *rules.Set { return e.cur.Load() }, nil).WithDrawSource(func(n int64) int64 {
		mu.Lock()
		defer mu.Unlock()
		if i >= len(values) {
			t.Errorf("draw %d (of %d) was not scripted", i+1, n)
			return 0
		}
		v := values[i]
		i++
		return v
	})
}

// atLimit gives a player as many copies of the fireball as the rules allow.
func (e *reviewEnv) atLimit(t *testing.T, player uuid.UUID) {
	t.Helper()
	for i := 0; i < 8; i++ {
		e.seed(t, player, fireball, "limit000000"+string(rune('a'+i)), 0, 1, 40, 31, 30, 20, 8)
	}
}

func (e *reviewEnv) coins(t *testing.T, player uuid.UUID) int64 {
	t.Helper()
	return balanceOf(t, e.db, e.ctx, player, "coin")
}

func (e *reviewEnv) entries(t *testing.T) int {
	t.Helper()
	return count(t, e.db, e.ctx, `SELECT count(*) FROM ledger_entry`)
}

func (e *reviewEnv) fund(t *testing.T, player uuid.UUID) {
	t.Helper()
	if _, err := grantOf(e.ctx, e.l, player, "coins", "fund:"+player.String(), false); err != nil {
		t.Fatalf("fund: %v", err)
	}
}

func (e *reviewEnv) observe(t *testing.T, match uuid.UUID, origin string, host uuid.UUID, players ...uuid.UUID) {
	t.Helper()
	for _, p := range players {
		if err := e.db.ObserveMatch(e.ctx, store.MatchClaim{MatchID: match, PlayerID: p, Source: "test", Origin: origin, HostPlayer: host}); err != nil {
			t.Fatalf("ObserveMatch: %v", err)
		}
	}
}

func reportLine(t *testing.T, res ledger.MatchReportPlayerResult, class string) ledger.MatchReportLineResult {
	t.Helper()
	for _, l := range res.Rewards {
		if l.Class == class {
			return l
		}
	}
	t.Fatalf("no line for %s in %+v", class, res.Rewards)
	return ledger.MatchReportLineResult{}
}

// F1. TestMatchReportWithholdsALineAtTheCopyLimit: one player at the copy limit does not fail a
// match report. The line that would pass the limit is withheld before anything of it is written
// and says why; that player's other lines, and every other player, are paid; a retry answers the
// same.
func TestMatchReportWithholdsALineAtTheCopyLimit(t *testing.T) {
	e := newReviewEnv(t)
	capped, nearly, fresh := e.p, uuid.New(), uuid.New()
	e.atLimit(t, capped)
	for i := 0; i < 7; i++ {
		e.seed(t, nearly, fireball, "nearly00000"+string(rune('a'+i)), 0, 1, 40, 31, 30, 20, 8)
	}
	match := uuid.New()
	e.observe(t, match, ledger.TierDedicated, uuid.Nil(), capped, nearly, fresh)
	entries := e.entries(t)

	req := ledger.MatchReportRequest{MatchID: match, Players: []ledger.MatchReportPlayer{
		{PlayerID: capped, Rewards: []ledger.MatchReportLine{
			{Class: "kit.and.coin", Count: 1}, {Class: "loot.resource.water_essence", Count: 3}, {Class: "starter.kit", Count: 1}}},
		{PlayerID: nearly, Rewards: []ledger.MatchReportLine{{Class: "kit.and.coin", Count: 2}}},
		{PlayerID: fresh, Rewards: []ledger.MatchReportLine{{Class: "starter.kit", Count: 1}}},
	}}
	res, err := e.l.ReportMatch(e.ctx, req)
	if err != nil {
		t.Fatalf("a match report with a player at the copy limit failed: %v", err)
	}
	if len(res.Players) != 3 {
		t.Fatalf("players answered = %d, want 3", len(res.Players))
	}

	// The capped player: both lines that grant a fireball are withheld whole, the essence is paid.
	got := res.Players[0]
	if got.Status != ledger.ReportApplied {
		t.Fatalf("capped player status = %q (%s)", got.Status, got.Code)
	}
	for _, class := range []string{"kit.and.coin", "starter.kit"} {
		if l := reportLine(t, got, class); l.Outcome != ledger.LineDropped || l.Paid != 0 || l.Reason != "instance_limit" {
			t.Errorf("capped player's %s line = %+v, want dropped for instance_limit", class, l)
		}
	}
	if l := reportLine(t, got, "loot.resource.water_essence"); l.Outcome != ledger.LinePaid || l.Paid != 3 {
		t.Errorf("capped player's essence line = %+v, want paid 3", l)
	}
	if e.held(t, capped, waterEssence) != 3 || e.held(t, capped, fireball) != 8 || e.held(t, capped, "spell.water_slicer") != 0 {
		t.Errorf("capped player holds water %d, fireball %d, water slicer %d; want 3, 8, 0",
			e.held(t, capped, waterEssence), e.held(t, capped, fireball), e.held(t, capped, "spell.water_slicer"))
	}
	// Nothing of a withheld line was written: no coin of kit.and.coin reached the player.
	if e.coins(t, capped) != 0 {
		t.Errorf("capped player has %d coin; a withheld line paid part of itself", e.coins(t, capped))
	}

	// One copy of room: a line of two is cut to the one that fits.
	got = res.Players[1]
	if l := reportLine(t, got, "kit.and.coin"); l.Outcome != ledger.LineClamped || l.Requested != 2 || l.Paid != 1 || l.Reason != "instance_limit" {
		t.Errorf("the line with room for one = %+v, want clamped to 1 for instance_limit", l)
	}
	if e.held(t, nearly, fireball) != 8 || e.coins(t, nearly) != 5 || len(got.Instances) != 1 {
		t.Errorf("nearly-full player: %d copies, %d coin, %d copies answered; want 8, 5, 1", e.held(t, nearly, fireball), e.coins(t, nearly), len(got.Instances))
	}

	// The player after them is paid in full.
	got = res.Players[2]
	if l := reportLine(t, got, "starter.kit"); l.Outcome != ledger.LinePaid || got.Status != ledger.ReportApplied || len(got.Instances) != 3 {
		t.Errorf("the next player = %+v", got)
	}
	if e.held(t, fresh, fireball) != 1 || e.held(t, fresh, waterEssence) != 10 {
		t.Errorf("the next player holds %d fireball and %d water essence; want 1 and 10", e.held(t, fresh, fireball), e.held(t, fresh, waterEssence))
	}
	// One coin pair was written, for the one kit.and.coin that was paid.
	if got := e.entries(t) - entries; got != 2 {
		t.Errorf("ledger entries written = %d, want 2", got)
	}

	// A retry of the whole report answers the same and moves nothing.
	events := e.events(t, capped) + e.events(t, nearly) + e.events(t, fresh)
	again, err := e.l.ReportMatch(e.ctx, req)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	for i, p := range again.Players {
		if !p.Replayed || !reflect.DeepEqual(p.Rewards, res.Players[i].Rewards) {
			t.Errorf("retry of player %d = %+v", i, p)
		}
	}
	if e.events(t, capped)+e.events(t, nearly)+e.events(t, fresh) != events {
		t.Error("a retried report moved an item")
	}
}

// F1, the other door. TestP2PSettlementWithholdsALineAtTheCopyLimit: a peer-hosted match settles
// through the same code, so a host at the copy limit must not leave the peer unpaid.
func TestP2PSettlementWithholdsALineAtTheCopyLimit(t *testing.T) {
	e := newReviewEnv(t)
	host, peer := e.p, uuid.New()
	e.atLimit(t, host)
	match := uuid.New()

	body, _ := json.Marshal(map[string]any{"run_id": "r1", "result": "completed",
		"fields":       map[string]string{"reward_classes": "starter.kit"},
		"participants": []map[string]any{{"player_id": host.String(), "present": true}, {"player_id": peer.String(), "present": true}}})
	if _, err := e.l.RecordP2PReport(e.ctx, store.P2PReportInput{MatchID: match, Reporter: host, Role: "host",
		Lines: []store.P2PReportLine{{Key: "outcome:r1", Kind: "outcome", Body: body}}}); err != nil {
		t.Fatalf("RecordP2PReport: %v", err)
	}
	e.observe(t, match, "p2p_host", host, host, peer)

	res, err := e.l.SettleP2P(e.ctx, e.cur.Load(), match)
	if err != nil {
		t.Fatalf("settlement with the host at the copy limit failed: %v", err)
	}
	if len(res.Players) != 2 {
		t.Fatalf("settled players = %+v", res.Players)
	}
	for _, p := range res.Players {
		l := reportLine(t, p, "starter.kit")
		switch p.PlayerID {
		case host:
			if l.Outcome != ledger.LineDropped || l.Reason != "instance_limit" {
				t.Errorf("host line = %+v, want dropped for instance_limit", l)
			}
		case peer:
			if l.Outcome != ledger.LinePaid {
				t.Errorf("peer line = %+v, want paid", l)
			}
		}
	}
	if e.held(t, peer, fireball) != 1 || e.held(t, peer, waterEssence) != 10 || e.held(t, host, fireball) != 8 || e.held(t, host, waterEssence) != 0 {
		t.Errorf("peer fireball %d water %d, host fireball %d water %d", e.held(t, peer, fireball), e.held(t, peer, waterEssence),
			e.held(t, host, fireball), e.held(t, host, waterEssence))
	}
}

// F2. TestAutoClaimAtTheCopyLimitDoesNotFailTheReport: a report that reaches an auto_claim step
// whose class would pass the copy limit still counts. The step is refused with its reason,
// nothing of the class is paid, and it is claimable once the player has room.
func TestAutoClaimAtTheCopyLimitDoesNotFailTheReport(t *testing.T) {
	e := newReviewEnv(t)
	e.atLimit(t, e.p)

	res, err := e.l.ReportFact(e.ctx, ledger.FactRequest{PlayerID: e.p, Fact: "match_end",
		Fields: map[string]json.RawMessage{"won": json.RawMessage("true"), "score": json.RawMessage("3")}, Key: "match-1", Reason: "test"})
	if err != nil {
		t.Fatalf("a fact report failed because an auto-claim met the copy limit: %v", err)
	}
	if len(res.AutoClaims) != 1 || res.AutoClaims[0].TrackID != "auto" || res.AutoClaims[0].Result != ledger.AutoClaimRefused ||
		res.AutoClaims[0].Code != "instance_limit" {
		t.Fatalf("auto claims = %+v, want the step refused for instance_limit", res.AutoClaims)
	}
	if len(res.Tracks) != 2 {
		t.Errorf("tracks = %+v, want both tracks moved", res.Tracks)
	}
	if e.coins(t, e.p) != 0 || e.held(t, e.p, fireball) != 8 {
		t.Errorf("a refused auto-claim paid part of its class: %d coin, %d copies", e.coins(t, e.p), e.held(t, e.p, fireball))
	}
	if got := count(t, e.db, e.ctx, `SELECT count(*) FROM progress_claim WHERE player_id = $1::uuid`, e.p.String()); got != 0 {
		t.Errorf("progress_claim rows = %d, want 0: the step is still owed", got)
	}

	// With room, the player claims the step the report could not pay.
	if _, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: "limit000000a", Key: "room"}); err != nil {
		t.Fatal(err)
	}
	claim, err := e.l.Claim(e.ctx, ledger.ClaimRequest{PlayerID: e.p, TrackID: "auto", Key: "claim-auto"})
	if err != nil || len(claim.Instances) != 1 {
		t.Fatalf("claim after making room = %+v, %v", claim, err)
	}
	if e.coins(t, e.p) != 5 || e.held(t, e.p, fireball) != 8 {
		t.Errorf("after the claim: %d coin, %d copies; want 5 and 8", e.coins(t, e.p), e.held(t, e.p, fireball))
	}
}

// The sweep. TestEveryGrantPathAtTheCopyLimit: every other door a copy can come through answers
// instance_limit, writes nothing (no coin, no charge, no journal row), does not burn its key or
// its claim, and works once the player has room.
func TestEveryGrantPathAtTheCopyLimit(t *testing.T) {
	e := newReviewEnv(t)
	p := e.p
	e.fund(t, p) // 100 coin
	e.atLimit(t, p)
	match := uuid.New()
	e.observe(t, match, ledger.TierDedicated, uuid.Nil(), p)
	if _, err := e.l.ReportFact(e.ctx, ledger.FactRequest{PlayerID: p, Fact: "match_end",
		Fields: map[string]json.RawMessage{"won": json.RawMessage("true"), "score": json.RawMessage("1")}, Key: "reach", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	due, err := e.ent.Create(e.ctx, entitlement.CreateRequest{PlayerID: p, Kind: "crate", Rule: "kit.and.coin", Source: "test", Key: "crate-due"})
	if err != nil {
		t.Fatalf("create entitlement: %v", err)
	}
	later, err := e.ent.Create(e.ctx, entitlement.CreateRequest{PlayerID: p, Kind: "crate", Rule: "kit.and.coin", Source: "test",
		AvailableAt: now.Add(2 * time.Hour), Key: "crate-later"})
	if err != nil {
		t.Fatalf("create entitlement: %v", err)
	}

	paths := []struct {
		name string
		key  string
		call func(key string) error
	}{
		{"a game server's grant", "grant", func(key string) error {
			_, err := e.l.Grant(e.ctx, ledger.GrantRequest{PlayerID: p, Key: key, Op: ledger.OpGrant, Reason: "test", Class: "kit.and.coin"})
			return err
		}},
		{"a loot class", match.String(), func(key string) error {
			_, err := e.l.Grant(e.ctx, ledger.GrantRequest{PlayerID: p, Key: key, Op: ledger.OpLoot, Reason: "match_reward", Class: "kit.and.coin", MatchID: match})
			return err
		}},
		{"a shop purchase", "buy", func(key string) error {
			_, err := e.l.Purchase(e.ctx, ledger.PurchaseRequest{PlayerID: p, OfferID: "buy.fireball", Quantity: 1, Key: key})
			return err
		}},
		{"a task claim", "claim", func(key string) error {
			_, err := e.l.Claim(e.ctx, ledger.ClaimRequest{PlayerID: p, TrackID: "manual", Key: key})
			return err
		}},
		{"an entitlement claim", "", func(string) error {
			_, err := e.ent.Claim(e.ctx, due.ID, p)
			return err
		}},
		{"an early entitlement claim", "early", func(key string) error {
			_, err := e.ent.ClaimEarly(e.ctx, entitlement.EarlyClaimRequest{ID: later.ID, PlayerID: p, Key: key})
			return err
		}},
		{"a roll of a pool that can drop one", "roll", func(key string) error {
			_, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: p, PoolID: "mixed", Count: 1, Key: key})
			return err
		}},
	}
	state := func() string {
		open, _ := e.ent.List(e.ctx, p, false)
		return strings.Join([]string{
			"coin", itoa(e.coins(t, p)), "copies", itoa(e.held(t, p, fireball)), "entries", itoa(int64(e.entries(t))),
			"events", itoa(int64(e.events(t, p))), "open", itoa(int64(len(open))),
			"purchases", itoa(int64(count(t, e.db, e.ctx, `SELECT count(*) FROM offer_purchase WHERE player_id = $1::uuid`, p.String()))),
			"claims", itoa(int64(count(t, e.db, e.ctx, `SELECT count(*) FROM progress_claim WHERE player_id = $1::uuid AND track_id = 'manual'`, p.String()))),
			"rolls", itoa(int64(count(t, e.db, e.ctx, `SELECT count(*) FROM gacha_roll WHERE player_id = $1::uuid`, p.String()))),
		}, " ")
	}
	before := state()
	for _, path := range paths {
		err := path.call(path.key)
		if !errors.Is(err, ledger.ErrInstanceLimit) {
			t.Errorf("%s at the copy limit = %v, want ErrInstanceLimit", path.name, err)
		}
		if got := state(); got != before {
			t.Errorf("%s at the copy limit changed something:\n before %s\n after  %s", path.name, before, got)
		}
		if path.key != "" && e.keyUsed(t, p, path.key) {
			t.Errorf("%s at the copy limit burnt its key", path.name)
		}
	}

	// The same calls, with the same keys, once there is room. Each makes one copy, so room is
	// made before each.
	for i, path := range paths {
		if path.name == "a roll of a pool that can drop one" {
			continue // its drop is drawn; the roll at the limit has its own test
		}
		if _, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: p, ItemID: fireball,
			UniqueRef: "limit000000" + string(rune('a'+i)), Key: "room-" + itoa(int64(i))}); err != nil {
			t.Fatalf("make room: %v", err)
		}
		if err := path.call(path.key); err != nil {
			t.Errorf("%s with room = %v", path.name, err)
		}
		if e.held(t, p, fireball) != 8 {
			t.Errorf("%s with room left %d copies, want 8", path.name, e.held(t, p, fireball))
		}
	}

	// And the routes answer it as their own code, not as a fault.
	d := api.Deps{Ledger: e.l, Instances: e.l, Possessions: e.l, Entitlements: e.ent, EarlyClaims: e.ent, Rules: func() *rules.Set { return e.cur.Load() }}
	other := uuid.New()
	e.atLimit(t, other)
	crate, err := e.ent.Create(e.ctx, entitlement.CreateRequest{PlayerID: other, Kind: "crate", Rule: "kit.and.coin", Source: "test", Key: "crate-route"})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		pattern, path, body string
	}{
		"grants": {http.MethodPost + " " + api.InternalPrefix + "/grants", "/internal/economy/grants",
			`{"player_id":"` + other.String() + `","key":"route-grant","reason":"test","class":"grant.kit"}`},
		"entitlement claim": {http.MethodPost + " " + api.InternalPrefix + "/entitlements/{id}/claim", "/internal/economy/entitlements/" + crate.ID.String() + "/claim",
			`{"player_id":"` + other.String() + `","key":"route-claim"}`},
	} {
		mux := http.NewServeMux()
		mux.Handle(tc.pattern, api.Handlers(d)[tc.pattern])
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
		var env errorEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		if rec.Code != http.StatusConflict || env.Error.Code != "instance_limit" {
			t.Errorf("%s route at the copy limit = %d %s, want 409 instance_limit", name, rec.Code, rec.Body.String())
		}
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// F3. TestAReplayIsAnsweredWhateverTheRulesBecame: an upgrade and a dismantle that committed are
// answered from what they stored when the same key comes again, even after the rules have been
// republished without the material, without the item, or without the block.
func TestAReplayIsAnsweredWhateverTheRulesBecame(t *testing.T) {
	e := newReviewEnv(t)
	if _, err := grantOf(e.ctx, e.l, e.p, "dev.essences", "essences", false); err != nil {
		t.Fatal(err)
	}
	up := e.seed(t, e.p, fireball, "k3f9a2c17d0q", 3, 1, 54, 31, 30, 20, 8)
	gone := e.seed(t, e.p, fireball, "dismantled01", 0, 1, 30, 31, 30, 20, 8)

	first, err := e.upgrade(e.l, e.p, fireball, up, "up", mats(fireEssence, 5))
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	dismantled, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: gone, Key: "gone"})
	if err != nil {
		t.Fatalf("dismantle: %v", err)
	}
	fire := e.held(t, e.p, fireEssence)

	for name, edit := range map[string]func(doc map[string]any){
		"without the material": func(doc map[string]any) {
			inst := doc["instances"].(map[string]any)
			delete(inst["materials"].(map[string]any), "resource.fire_essence")
			for _, it := range inst["items"].(map[string]any) {
				it.(map[string]any)["dismantle"] = []any{}
			}
		},
		"without the item": func(doc map[string]any) {
			delete(doc["instances"].(map[string]any)["items"].(map[string]any), "spell.fireball")
		},
		"without the block": func(doc map[string]any) { delete(doc, "instances") },
	} {
		e.cur.Store(loadReview(t, "r43", edit))

		again, err := e.upgrade(e.l, e.p, fireball, up, "up", mats(fireEssence, 5))
		if err != nil || !again.Replayed {
			t.Errorf("%s: the retried upgrade = %+v, %v; want the stored answer", name, again, err)
			continue
		}
		again.Replayed = false
		a, _ := json.Marshal(again)
		b, _ := json.Marshal(first)
		if string(a) != string(b) {
			t.Errorf("%s: the retried upgrade answered something else", name)
		}
		back, err := e.l.DismantleInstance(e.ctx, ledger.InstanceDismantleRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: gone, Key: "gone"})
		if err != nil || !back.Replayed || !reflect.DeepEqual(back.Items, dismantled.Items) {
			t.Errorf("%s: the retried dismantle = %+v, %v; want the stored answer", name, back, err)
		}
		if e.held(t, e.p, fireEssence) != fire {
			t.Errorf("%s: a replay moved materials", name)
		}
		// A new key is judged by the rules in force, as it should be.
		if _, err := e.upgrade(e.l, e.p, fireball, up, "new-"+strings.ReplaceAll(name, " ", "-"), mats(fireEssence, 6)); err == nil {
			t.Errorf("%s: a new upgrade was accepted under rules that do not allow it", name)
		}
	}
}

// F4. TestRollAndGrantDoNotDeadlock: a roll of a pool that drops a copy or a plain stack, and a
// grant of a class that holds both, run against each other for one player. Before the lock order
// was one rule the roll held a count lock and wanted a plain row while the grant held that row
// and wanted the lock, and Postgres answered 40P01.
func TestRollAndGrantDoNotDeadlock(t *testing.T) {
	e := newReviewEnv(t)
	for round := 0; round < 12; round++ {
		p := uuid.New()
		e.fund(t, p)
		var wg sync.WaitGroup
		errs := make([]error, 6)
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				key := "r" + itoa(int64(round)) + "-" + itoa(int64(i))
				if i%2 == 0 {
					_, errs[i] = e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: p, PoolID: "mixed", Count: 2, Key: key})
				} else {
					_, errs[i] = grantOf(e.ctx, e.l, p, "starter.kit", key, false)
				}
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			// Three rolls of two and three kits can reach the copy limit; that refusal is fine.
			if err != nil && !errors.Is(err, ledger.ErrInstanceLimit) {
				t.Fatalf("round %d, call %d: %v", round, i, err)
			}
		}
		if got := e.held(t, p, fireball); got > 8 {
			t.Fatalf("round %d: %d copies, past the limit", round, got)
		}
	}
}

// F6. TestACopyAboveARetunedMaximumStillUpgrades: the declaration is retuned so that a value a
// copy already stores is above its attribute's max. The upgrade holds only what it changes to
// the declaration: the stored value stays as it is, is not raised, and the copy levels up.
func TestACopyAboveARetunedMaximumStillUpgrades(t *testing.T) {
	e := newReviewEnv(t)
	if _, err := grantOf(e.ctx, e.l, e.p, "dev.essences", "essences", false); err != nil {
		t.Fatal(err)
	}
	// Rolled under the old numbers: primary 150 and first secondary 120.
	ref := e.seed(t, e.p, fireball, "retunedcopy1", 3, 1, 150, 31, 120, 20, 8)

	// The retune: every value attribute now tops out at 100, and every kind at 70.
	e.cur.Store(loadReview(t, "r43", func(doc map[string]any) {
		for name, spec := range doc["item_attrs"].(map[string]any) {
			if strings.HasSuffix(name, "_val") {
				spec.(map[string]any)["max"] = 100
			}
		}
		for _, k := range doc["instances"].(map[string]any)["kinds"].(map[string]any) {
			kind := k.(map[string]any)
			limit := min(kind["max"].(float64), 70)
			kind["max"] = limit
			for _, band := range []string{"primary_start", "start"} {
				if b, ok := kind[band].([]any); ok {
					hi := min(b[1].(float64), limit)
					kind[band] = []any{min(b[0].(float64), hi), hi}
				}
			}
		}
	}))

	res, err := e.upgrade(e.scripted(t, 0, 0), e.p, fireball, ref, "retuned", mats(fireEssence, 5))
	if err != nil {
		t.Fatalf("an upgrade of a copy holding a value above a lowered maximum failed: %v", err)
	}
	got := e.attrsOf(t, e.p, fireball, ref)
	if res.LevelAfter != 4 || got[0] != 4 {
		t.Errorf("level = %d, want 4", got[0])
	}
	if got[2] != 150 || got[4] != 120 || res.Steps[0].Primary.Add != 0 {
		t.Errorf("attrs = %v, primary gain %d; the values above the new maximum must stay and not be raised", got, res.Steps[0].Primary.Add)
	}
	// What the upgrade did write fits the new declaration: the unlocked secondary.
	if r := res.Steps[0].Rolled; r == nil || !r.Unlock || r.Value > 100 || got[7] == 0 {
		t.Errorf("rolled = %+v, attrs = %v; want a new secondary inside the new maximum", r, got)
	}
	// The next level raises a secondary; the one above its cap is not a candidate.
	next, err := e.upgrade(e.scripted(t, 0, 0), e.p, fireball, ref, "retuned-2", mats(fireEssence, 6))
	if err != nil {
		t.Fatalf("second upgrade: %v", err)
	}
	for _, o := range next.Steps[0].Odds {
		if o.Slot == 1 {
			t.Errorf("the secondary above its cap is a raise candidate: %+v", next.Steps[0].Odds)
		}
	}
	if got := e.attrsOf(t, e.p, fireball, ref); got[4] != 120 {
		t.Errorf("the secondary above its cap changed: %v", got)
	}
}

// F7. TestUpgradeUnderAnotherReleaseIsRefused: a caller that says which release it worked its
// odds out under is not rolled under another. Nothing is spent and the key is not burnt; without
// the field nothing changes; and a replay is still a replay.
func TestUpgradeUnderAnotherReleaseIsRefused(t *testing.T) {
	e := newReviewEnv(t)
	if _, err := grantOf(e.ctx, e.l, e.p, "dev.essences", "essences", false); err != nil {
		t.Fatal(err)
	}
	ref := e.seed(t, e.p, fireball, "k3f9a2c17d0q", 3, 1, 54, 31, 30, 20, 8)
	// Five materials is one level from 3, six is one level from 4.
	callWith := func(key, release string, pot int) (ledger.InstanceUpgradeResult, error) {
		return e.l.UpgradeInstance(e.ctx, ledger.InstanceUpgradeRequest{PlayerID: e.p, ItemID: fireball, UniqueRef: ref,
			Materials: mats(fireEssence, pot), Key: key, Release: release})
	}
	call := func(key, release string) (ledger.InstanceUpgradeResult, error) { return callWith(key, release, 5) }

	events := e.events(t, e.p)
	if _, err := call("stale", "r41"); !errors.Is(err, ledger.ErrReleaseChanged) {
		t.Fatalf("an upgrade naming another release = %v, want ErrReleaseChanged", err)
	}
	if e.events(t, e.p) != events || e.held(t, e.p, fireEssence) != 100 || e.keyUsed(t, e.p, "stale") || e.attrsOf(t, e.p, fireball, ref)[0] != 3 {
		t.Error("an upgrade refused for its release changed something")
	}

	// The release in force, with the same key: it lands.
	res, err := call("stale", "r42")
	if err != nil || res.Release != "r42" || res.LevelAfter != 4 {
		t.Fatalf("an upgrade naming the release in force = %+v, %v", res, err)
	}
	// The rules move on. A retry of what committed is answered, whatever release it names.
	e.cur.Store(loadReview(t, "r43", nil))
	if again, err := call("stale", "r42"); err != nil || !again.Replayed {
		t.Errorf("a retry after the rules moved on = %+v, %v; want the stored answer", again, err)
	}
	if _, err := call("fresh", "r42"); !errors.Is(err, ledger.ErrReleaseChanged) {
		t.Errorf("a new upgrade naming the old release = %v, want ErrReleaseChanged", err)
	}
	// No release named: the request is not checked against one.
	if res, err := callWith("unnamed", "", 6); err != nil || res.Release != "r43" {
		t.Errorf("an upgrade naming no release = %+v, %v", res, err)
	}

	// On the route it is its own code.
	rec := e.asPlayer(e.p, api.PlayerInstanceUpgrade(api.Deps{Instances: e.l, Rules: func() *rules.Set { return e.cur.Load() }}), http.MethodPost,
		`{"item":"spell.fireball","unique_ref":"`+ref+`","idempotency_key":"route","release":"r1","materials":[{"item":"resource.fire_essence","amount":7}]}`)
	var env errorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if rec.Code != http.StatusConflict || env.Error.Code != "release_changed" {
		t.Errorf("route = %d %s, want 409 release_changed", rec.Code, rec.Body.String())
	}
}

// F11. TestOwnedListStaysInsideTheRosterAndSaysWhatItLeftOut: with few players a full collection
// is listed whole. With a match of 64 the lists share one byte budget that fits the Allocator's
// body limit, ids are never left out, and a list that had to leave descriptors out says how many,
// in the list itself and beside it.
func TestOwnedListStaysInsideTheRosterAndSaysWhatItLeftOut(t *testing.T) {
	e := newReviewEnv(t)
	inst := e.cur.Load().Instances()
	players := make([]uuid.UUID, 64)
	for i := range players {
		players[i] = uuid.New()
		for _, item := range inst.Items() {
			for c := 0; c < 8; c++ {
				e.seed(t, players[i], item, "full0000000"+string(rune('a'+c)), 12, 255, 10000, 255, 10000, 255, 10000, 255, 10000, 255, 10000)
			}
		}
	}

	// Four players: every copy is listed and nothing says otherwise.
	few, err := e.l.OwnedList(e.ctx, players[:4], "spell.")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range players[:4] {
		if list := few.Players[p.String()]; len(list) != 81 {
			t.Errorf("a full collection among four players lists %d entries, want 81", len(list))
		}
	}
	if len(few.Omitted) != 0 {
		t.Errorf("omitted = %v, want nothing left out among four players", few.Omitted)
	}

	// Sixty-four players, every one with a full collection at the largest numbers.
	all, err := e.l.OwnedList(e.ctx, players, "spell.")
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, p := range players {
		list := all.Players[p.String()]
		if len(list) > rosterMaxEntries {
			t.Fatalf("a list has %d entries", len(list))
		}
		ids, descriptors, marker := 0, 0, ""
		for _, entry := range list {
			total += len(entry) + 3
			if !rosterEntry.MatchString(entry) || len(entry) > rosterMaxEntryLength {
				t.Fatalf("%q is not a roster entry", entry)
			}
			switch {
			case strings.HasPrefix(entry, store.OwnedOmittedPrefix):
				marker = entry
			case strings.Count(entry, ":") == 0:
				ids++
			default:
				descriptors++
			}
		}
		if ids != 9 {
			t.Fatalf("a list names %d items, want all 9: ids are never left out", ids)
		}
		left := all.Omitted[p.String()]
		if descriptors+left != 72 || left == 0 {
			t.Fatalf("a list carries %d descriptors and says %d were left out; want them to add up to 72", descriptors, left)
		}
		if marker != store.OwnedOmittedPrefix+itoa(int64(left)) || list[len(list)-1] != marker {
			t.Fatalf("the list ends with %q, want the marker %s%d", list[len(list)-1], store.OwnedOmittedPrefix, left)
		}
	}
	// The Allocator reads at most 256 KiB of roster body. The lists take at most three quarters.
	if total > 192<<10 {
		t.Errorf("the lists weigh %d bytes as JSON, past the 192 KiB they may", total)
	}
	if total < 150<<10 {
		t.Errorf("the lists weigh only %d bytes: the budget is not being used", total)
	}

	// The route says it too.
	body, _ := json.Marshal(map[string]any{"player_ids": []string{players[0].String(), players[1].String()}, "prefix": "spell."})
	mux := http.NewServeMux()
	pattern := http.MethodPost + " " + api.InternalPrefix + "/players/owned"
	mux.Handle(pattern, api.Handlers(api.Deps{Possessions: e.l})[pattern])
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/economy/players/owned", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"omitted"`) {
		t.Errorf("two players = %d %.200s; want everything listed and no omitted member", rec.Code, rec.Body.String())
	}
}

// TestLoadRefusesACollectionARosterCouldNotList: rules under which a full collection is more
// entries than a roster holds per player are refused, so with few players nothing is ever cut.
func TestLoadRefusesACollectionARosterCouldNotList(t *testing.T) {
	_, err := rules.Load(reviewDocs(t, func(doc map[string]any) {
		doc["instances"].(map[string]any)["max_per_item"] = 14 // 9 items x (14 + 1) = 135 entries
	}), "r1", "config")
	if err == nil || !strings.Contains(err.Error(), "instances.max_per_item: 9 instanced items of up to 14 copies each is 135 roster entries") {
		t.Errorf("err = %v, want the roster-entries refusal", err)
	}
	if _, err := rules.Load(reviewDocs(t, func(doc map[string]any) {
		doc["instances"].(map[string]any)["max_per_item"] = 13 // 9 x 14 = 126
	}), "r1", "config"); err != nil {
		t.Errorf("13 copies of 9 items fit a roster and were refused: %v", err)
	}
}

// The item read: TestItemReadOfAnItemHeldOnlyAsCopies. Held, and no row whose attrs are "the
// item's": a copy's rolled numbers are not answered as the item's.
func TestItemReadOfAnItemHeldOnlyAsCopies(t *testing.T) {
	e := newReviewEnv(t)
	e.seed(t, e.p, fireball, "a00000000001", 7, 1, 90, 31, 60, 20, 8)
	facts, err := e.l.Item(e.ctx, fireball, e.p)
	if err != nil || facts.Owned == nil || !*facts.Owned {
		t.Fatalf("item read = %+v, %v; want owned", facts, err)
	}
	if len(facts.Attrs) != 0 {
		t.Errorf("attrs = %v, want none: the item is held only as copies", facts.Attrs)
	}
	// With a plain row beside the copies, the plain row's attrs are the item's, as before.
	if _, err := e.db.Pool.Exec(e.ctx, `
		INSERT INTO inventory_item (id, player_id, item_id, qty, attrs, source) VALUES ($1::uuid, $2::uuid, $3, 1, '{"level": 2}'::jsonb, 'test')`,
		uuid.New().String(), e.p.String(), fireball); err != nil {
		t.Fatal(err)
	}
	facts, err = e.l.Item(e.ctx, fireball, e.p)
	if err != nil || facts.Attrs.Int("level") != 2 || len(facts.Attrs) != 1 {
		t.Errorf("attrs with a plain row = %v, %v; want the plain row's", facts.Attrs, err)
	}
}

var _ = context.Background
var _ = instances.MaxRosterEntries
