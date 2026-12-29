package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// Lifetime terms and gauge counters (2026-11-03).
//
// These are the two properties an achievement needs that a daily mission does not: a period that
// never resets, and a counter whose peak is the thing a step measures — a win streak that falls to
// zero on a loss but whose "five in a row" rung stays earned.

// gaugeTasksDoc is this file's ladder: two counts that only ever rise, and a streak that falls.
//
// streak.peak is a lifetime track over a gauge counter, which is the shape of "reach a five-win
// streak at some point in your life"; streak.today is the same counter on a daily term, which is
// "reach three in a row today". Both listen to battle.streak and both must say counter_mode gauge:
// one counter has one mode.
const gaugeTasksDoc = `{
  "tracks": [
    {"id": "daily.win", "counter": "battle.win",
     "term": {"kind": "daily", "reset_hour": 0},
     "steps": [{"target": 1, "class": "mission.small"}]},
    {"id": "lifetime.win", "counter": "battle.win",
     "term": {"kind": "lifetime"},
     "steps": [{"target": 2, "class": "mission.small"}]},
    {"id": "streak.peak", "counter": "battle.streak", "counter_mode": "gauge",
     "term": {"kind": "lifetime"},
     "steps": [{"target": 5, "class": "mission.big"}]},
    {"id": "streak.today", "counter": "battle.streak", "counter_mode": "gauge",
     "term": {"kind": "daily", "reset_hour": 0},
     "steps": [{"target": 3, "class": "mission.small"}]}
  ]
}`

// gaugeFixture is one test's ledger over a truncated database with gaugeTasksDoc loaded, and a clock
// the test moves by hand.
type gaugeFixture struct {
	db     *store.DB
	ledger *store.Ledger
	ctx    context.Context
	now    time.Time
}

func newGauge(t *testing.T) *gaugeFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)

	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules: []byte(testRulesDoc),
		rules.NamespaceTasks: []byte(gaugeTasksDoc),
	}, "42", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}

	f := &gaugeFixture{db: db, ctx: ctx, now: time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)}
	f.ledger = store.NewLedger(db, func() *rules.Set { return set }, nil).
		WithClock(func() time.Time { return f.now })
	return f
}

// coin is the player's coin balance, which is how a test sees whether a claim paid once or twice.
func (f *gaugeFixture) coin(t *testing.T, player uuid.UUID) int64 {
	t.Helper()
	var out int64
	err := f.db.Pool.QueryRow(f.ctx, `
		SELECT COALESCE(b.balance, 0)
		FROM ledger_account a LEFT JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid AND a.currency = 'coin'`,
		player.String()).Scan(&out)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatalf("read balance: %v", err)
	}
	return out
}

// track finds one track's state in a Tasks answer.
func track(t *testing.T, states []ledger.TrackState, id string) ledger.TrackState {
	t.Helper()
	for _, state := range states {
		if state.TrackID == id {
			return state
		}
	}
	t.Fatalf("track %q missing from %+v", id, states)
	return ledger.TrackState{}
}

// progressOf finds one track's answer in a gauge report.
func progressOf(t *testing.T, tracks []ledger.TrackProgress, id string) ledger.TrackProgress {
	t.Helper()
	for _, tr := range tracks {
		if tr.TrackID == id {
			return tr
		}
	}
	t.Fatalf("track %q missing from %+v", id, tracks)
	return ledger.TrackProgress{}
}

// gaugeRow reads the counter row straight out of Postgres, so an assertion is about what is stored
// rather than about what a call answered.
func (f *gaugeFixture) gaugeRow(t *testing.T, player uuid.UUID, counter, period string) (value, best int64) {
	t.Helper()
	err := f.db.Pool.QueryRow(f.ctx, `
		SELECT value, best FROM progress_counter
		WHERE player_id = $1::uuid AND counter = $2 AND period = $3`,
		player.String(), counter, period).Scan(&value, &best)
	if err != nil {
		t.Fatalf("read counter row: %v", err)
	}
	return value, best
}

// TestLifetimeTrackSurvivesTheDayBoundary: a lifetime ladder's progress is not emptied by midnight,
// because its term's period is the constant "all". The daily ladder on the same counter does empty,
// which is what makes this a test of the term rather than of the store happening to keep rows.
//
// It also covers the claim side: the lifetime step is claimed once and refused afterwards — in the
// same period and in a new one, which for a lifetime track is the same period by definition — and the
// ledger pays once.
func TestLifetimeTrackSurvivesTheDayBoundary(t *testing.T) {
	f := newGauge(t)
	player := uuid.New()

	if _, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{
		PlayerID: player, Counter: "battle.win", Delta: 2, Key: "match-1", Reason: "test",
	}); err != nil {
		t.Fatalf("report: %v", err)
	}
	states, err := f.ledger.Tasks(f.ctx, player)
	if err != nil {
		t.Fatalf("Tasks: %v", err)
	}
	lifetime := track(t, states, "lifetime.win")
	if lifetime.Value != 2 || lifetime.Period != "all" {
		t.Fatalf("lifetime.win = %+v, want value 2 in period \"all\"", lifetime)
	}
	if !lifetime.Steps[0].Claimable {
		t.Fatalf("lifetime.win step 0 is not claimable at 2: %+v", lifetime.Steps[0])
	}

	claim, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "lifetime.win", Key: "c1"})
	if err != nil {
		t.Fatalf("claim lifetime.win: %v", err)
	}
	if claim.Period != "all" || claim.Step != 0 {
		t.Errorf("claim = period %q step %d, want period \"all\" step 0", claim.Period, claim.Step)
	}
	if got := f.coin(t, player); got != 10 {
		t.Fatalf("coin after the claim = %d, want 10", got)
	}

	// The same counter read the next day: the daily ladder is empty and the lifetime one is not.
	f.now = f.now.Add(24 * time.Hour)
	states, err = f.ledger.Tasks(f.ctx, player)
	if err != nil {
		t.Fatalf("Tasks after midnight: %v", err)
	}
	if got := track(t, states, "daily.win").Value; got != 0 {
		t.Errorf("daily.win = %d the next day, want 0", got)
	}
	after := track(t, states, "lifetime.win")
	if after.Value != 2 {
		t.Errorf("lifetime.win = %d the next day, want the accumulated 2", after.Value)
	}
	if !after.Steps[0].Claimed {
		t.Error("the lifetime step is unclaimed in the next day's read")
	}

	// A claim in the new period is the same period, and the step is already claimed: refused, and
	// nothing is paid a second time.
	second := ledger.ClaimRequest{PlayerID: player, TrackID: "lifetime.win", Key: "c2"}
	if _, err := f.ledger.Claim(f.ctx, second); !errors.Is(err, ledger.ErrTrackNotClaimable) {
		t.Fatalf("a second lifetime claim = %v, want ErrTrackNotClaimable", err)
	}
	if got := f.coin(t, player); got != 10 {
		t.Errorf("coin after the refused second claim = %d, want 10", got)
	}
}

// TestGaugeKeepsThePeakThroughAReset: set 5, set 0, set 3 leaves the counter at 3 and its high-water
// mark at 5; a step targeting 5 is still reachable at 3, because a gauge step is measured against the
// peak. That is the whole reason a gauge has two numbers: "you have reached five in a row" is a fact
// about the past, and a player who then loses should not lose the achievement with the streak.
//
// The claim pays once: the second claim of the same rung is refused and the balance is unchanged.
func TestGaugeKeepsThePeakThroughAReset(t *testing.T) {
	f := newGauge(t)
	player := uuid.New()
	set := func(key string, value int64) ledger.GaugeResult {
		t.Helper()
		res, err := f.ledger.SetGauge(f.ctx, ledger.GaugeRequest{
			PlayerID: player, Counter: "battle.streak", Value: value, Key: key, Reason: "test",
		})
		if err != nil {
			t.Fatalf("set gauge %d: %v", value, err)
		}
		return res
	}

	set("streak-5", 5)
	set("streak-0", 0)
	last := set("streak-3", 3)

	for _, want := range []struct {
		track string
		value int64
		best  int64
	}{{"streak.peak", 3, 5}, {"streak.today", 3, 5}} {
		got := progressOf(t, last.Tracks, want.track)
		if got.Value != want.value || got.Best != want.best {
			t.Errorf("%s after set 5/0/3 = value %d best %d, want value %d best %d",
				want.track, got.Value, got.Best, want.value, want.best)
		}
	}
	if value, best := f.gaugeRow(t, player, "battle.streak", "all"); value != 3 || best != 5 {
		t.Errorf("stored row = value %d best %d, want value 3 best 5", value, best)
	}

	states, err := f.ledger.Tasks(f.ctx, player)
	if err != nil {
		t.Fatalf("Tasks: %v", err)
	}
	peak := track(t, states, "streak.peak")
	if peak.Value != 3 || peak.Best != 5 || peak.Mode != rules.ModeGauge {
		t.Fatalf("streak.peak = %+v, want value 3, best 5, mode gauge", peak)
	}
	if !peak.Steps[0].Reached || !peak.Steps[0].Claimable {
		t.Fatalf("the 5-streak step is not reached at a peak of 5: %+v", peak.Steps[0])
	}

	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "streak.peak", Key: "claim-1"}); err != nil {
		t.Fatalf("claim the peak: %v", err)
	}
	if got := f.coin(t, player); got != 40 {
		t.Fatalf("coin after the peak claim = %d, want 40", got)
	}
	again := ledger.ClaimRequest{PlayerID: player, TrackID: "streak.peak", Key: "claim-2"}
	if _, err := f.ledger.Claim(f.ctx, again); !errors.Is(err, ledger.ErrTrackNotClaimable) {
		t.Fatalf("a second claim of the peak = %v, want ErrTrackNotClaimable", err)
	}
	if got := f.coin(t, player); got != 40 {
		t.Errorf("coin after the refused second claim = %d, want 40", got)
	}

	// The peak is per period, and that is what makes one gauge counter serve both ladders: at the
	// next day's boundary the lifetime track's mark is still 5, and the daily track's is a new row
	// that has not been set yet.
	f.now = f.now.Add(24 * time.Hour)
	states, err = f.ledger.Tasks(f.ctx, player)
	if err != nil {
		t.Fatalf("Tasks after midnight: %v", err)
	}
	if got := track(t, states, "streak.peak"); got.Best != 5 || got.Value != 3 {
		t.Errorf("streak.peak the next day = value %d best %d, want value 3 best 5", got.Value, got.Best)
	}
	if got := track(t, states, "streak.today"); got.Best != 0 || got.Value != 0 {
		t.Errorf("streak.today the next day = value %d best %d, want 0 and 0", got.Value, got.Best)
	}
}

// TestGaugeSetIsIdempotentOnItsKey: the same key twice writes nothing the second time. A gauge is set,
// not added to, so a replay cannot double-count by definition — the risk is the other one, that a
// stale replay from an out-of-order packet re-sets the counter to an old value and, worse, is read as
// a new peak. Neither happens: the key is the write's identity, and the answer on a replay is where
// the counter stands now rather than where it stood then.
func TestGaugeSetIsIdempotentOnItsKey(t *testing.T) {
	f := newGauge(t)
	player := uuid.New()
	send := func(key string, value int64) ledger.GaugeResult {
		t.Helper()
		res, err := f.ledger.SetGauge(f.ctx, ledger.GaugeRequest{
			PlayerID: player, Counter: "battle.streak", Value: value, Key: key, Reason: "test",
		})
		if err != nil {
			t.Fatalf("set gauge %d under %q: %v", value, key, err)
		}
		return res
	}
	peak := func(res ledger.GaugeResult) (value, best int64) {
		t.Helper()
		tr := progressOf(t, res.Tracks, "streak.peak")
		return tr.Value, tr.Best
	}

	send("set-5", 5)
	send("set-0", 0)

	replay := send("set-5", 5)
	if !replay.Replayed {
		t.Error("a repeated key did not answer as a replay")
	}
	if value, best := peak(replay); value != 0 || best != 5 {
		t.Errorf("the replay answered value %d best %d, want the counter as it stands (0, 5)", value, best)
	}
	if value, best := f.gaugeRow(t, player, "battle.streak", "all"); value != 0 || best != 5 {
		t.Errorf("after the replay the row is value %d best %d, want value 0 best 5", value, best)
	}

	// A later, higher set lifts the mark; replaying the stale 5 afterwards changes neither number.
	send("set-8", 8)
	stale := send("set-5", 5)
	if value, best := peak(stale); value != 8 || best != 8 {
		t.Errorf("a stale replay answered value %d best %d, want 8 and 8", value, best)
	}
	if value, best := f.gaugeRow(t, player, "battle.streak", "all"); value != 8 || best != 8 {
		t.Errorf("a stale replay moved the row to value %d best %d, want 8 and 8", value, best)
	}
}

// TestCounterModesRefuseEachOther: a delta at a gauge and a value at a cumulative counter are both
// refused by name, and nothing is written. Coercing either would change what a counter means — a
// delta added to a streak counts wins rather than consecutive ones, and a value set on a total
// discards every report before it.
//
// The same block covers the shape refusals a gauge report has of its own: a negative value, a counter
// no track listens to, and a key already spent on the other route.
func TestCounterModesRefuseEachOther(t *testing.T) {
	f := newGauge(t)
	player := uuid.New()

	if _, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{
		PlayerID: player, Counter: "battle.streak", Delta: 1, Key: "m1", Reason: "test",
	}); !errors.Is(err, ledger.ErrCounterMode) {
		t.Errorf("a delta at a gauge counter = %v, want ErrCounterMode", err)
	}
	if _, err := f.ledger.SetGauge(f.ctx, ledger.GaugeRequest{
		PlayerID: player, Counter: "battle.win", Value: 3, Key: "g1", Reason: "test",
	}); !errors.Is(err, ledger.ErrCounterMode) {
		t.Errorf("a value at a cumulative counter = %v, want ErrCounterMode", err)
	}
	if _, err := f.ledger.SetGauge(f.ctx, ledger.GaugeRequest{
		PlayerID: player, Counter: "battle.streak", Value: -1, Key: "g2", Reason: "test",
	}); !errors.Is(err, ledger.ErrInvalidRequest) {
		t.Errorf("a negative gauge value = %v, want ErrInvalidRequest", err)
	}
	if _, err := f.ledger.SetGauge(f.ctx, ledger.GaugeRequest{
		PlayerID: player, Counter: "battle.nothing", Value: 1, Key: "g3", Reason: "test",
	}); !errors.Is(err, ledger.ErrUnknownCounter) {
		t.Errorf("a gauge report for an unknown counter = %v, want ErrUnknownCounter", err)
	}

	var rows int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM progress_counter`).Scan(&rows); err != nil {
		t.Fatalf("count counters: %v", err)
	}
	if rows != 0 {
		t.Errorf("%d counter rows were written by calls that were refused", rows)
	}

	// The two routes key separately: a key spent setting a gauge cannot then advance a cumulative
	// counter, because the stored answer belongs to the other operation.
	if _, err := f.ledger.SetGauge(f.ctx, ledger.GaugeRequest{
		PlayerID: player, Counter: "battle.streak", Value: 2, Key: "shared", Reason: "test",
	}); err != nil {
		t.Fatalf("set gauge: %v", err)
	}
	if _, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{
		PlayerID: player, Counter: "battle.win", Delta: 1, Key: "shared", Reason: "test",
	}); !errors.Is(err, ledger.ErrIdempotencyReuse) {
		t.Errorf("one key on both routes = %v, want ErrIdempotencyReuse", err)
	}
}

// A gauge counter's implicit fact is a real fact name, and a document may declare it explicitly, so
// the facts route can be asked to advance the very counter /progress refuses to advance. It has to
// refuse it too, and before anything is written: the facts path adds, and adding one to a streak
// counts wins rather than consecutive wins, which is the difference the ladder is for.
func TestFactsRouteCannotAdvanceAGaugeCounter(t *testing.T) {
	f := newGauge(t)
	player := uuid.New()

	if _, err := f.ledger.ReportFact(f.ctx, ledger.FactRequest{
		PlayerID: player, Fact: rules.CounterFact("battle.streak"),
		Fields: map[string]json.RawMessage{"value": json.RawMessage("1")},
		Key:    "fact-1", Reason: "test",
	}); !errors.Is(err, ledger.ErrCounterMode) {
		t.Errorf("reporting a gauge counter's implicit fact = %v, want ErrCounterMode", err)
	}

	var rows int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM progress_counter`).Scan(&rows); err != nil {
		t.Fatalf("count counters: %v", err)
	}
	if rows != 0 {
		t.Errorf("%d counter rows were written by a fact report that was refused", rows)
	}
}
