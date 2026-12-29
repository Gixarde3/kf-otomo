package store_test

import (
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// The fact document these tests run under. It declares two facts, exercises count, sum and max,
// and keeps every condition over at least two fields so `all`, `any` and `not` each have something
// real to decide.
const testFactTasksDoc = `{
  "facts": {
    "match.ended": {"fields": {"won": "boolean", "mode": "text", "score": "integer", "duration_s": "integer", "at": "timestamp"}},
    "points.earned": {"fields": {"points": "integer"}}
  },
  "tracks": [
    {"id": "flag.wins", "on": "match.ended",
     "when": {"all": [{"field": "won", "eq": true}, {"field": "mode", "eq": "flag"}]},
     "measure": {"count": 1}, "term": {"kind": "lifetime"},
     "steps": [{"target": 2, "class": "mission.small"}]},
    {"id": "any.play", "on": "match.ended",
     "when": {"any": [{"field": "mode", "eq": "flag"}, {"field": "score", "gte": 10}]},
     "measure": {"count": 1}, "term": {"kind": "lifetime"},
     "steps": [{"target": 9, "class": "mission.small"}]},
    {"id": "not.flag", "on": "match.ended",
     "when": {"not": {"all": [{"field": "mode", "eq": "flag"}, {"field": "won", "eq": true}]}},
     "measure": {"count": 1}, "term": {"kind": "lifetime"},
     "steps": [{"target": 9, "class": "mission.small"}]},
    {"id": "flag.steps", "on": "match.ended",
     "when": {"all": [{"field": "won", "eq": true}, {"field": "mode", "eq": "flag"}]},
     "measure": {"count": 1}, "term": {"kind": "lifetime"},
     "steps": [{"target": 1, "class": "mission.small"}, {"target": 2, "class": "mission.big"}]},
    {"id": "points.week", "on": "points.earned", "measure": {"sum": "points"},
     "term": {"kind": "weekly", "reset_hour": 0},
     "steps": [{"target": 1000, "class": "mission.big"}]},
    {"id": "longest.match", "on": "match.ended", "measure": {"max": "duration_s"},
     "term": {"kind": "lifetime"}, "steps": [{"target": 300, "class": "mission.big"}]}
  ]
}`

// newFactLedger is the fixture over the fact document, with the same clock and ledger as newRich.
func newFactLedger(t *testing.T) *richFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)

	docs := map[string][]byte{
		rules.NamespaceRules: []byte(testRulesDoc),
		rules.NamespaceShop:  []byte(testShopDoc),
		rules.NamespaceGacha: []byte(testGachaDoc),
		rules.NamespaceTasks: []byte(testFactTasksDoc),
	}
	set, err := rules.Load(docs, "42", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}

	clock := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	f := &richFixture{db: db, ctx: ctx, set: set, now: clock}
	f.ledger = store.NewLedger(db, func() *rules.Set { return set }, nil).
		WithClock(func() time.Time { return f.now })
	return f
}

// matchFields is one match.ended report. Every declared field is present: the schema is closed in
// both directions, so an omitted field is a refusal rather than a zero.
func matchFields(won bool, mode string, score, duration int) map[string]json.RawMessage {
	modeJSON, _ := json.Marshal(mode)
	return map[string]json.RawMessage{
		"won":        json.RawMessage(strconv.FormatBool(won)),
		"mode":       json.RawMessage(modeJSON),
		"score":      json.RawMessage(strconv.Itoa(score)),
		"duration_s": json.RawMessage(strconv.Itoa(duration)),
		"at":         json.RawMessage(`"2026-10-28T12:00:00Z"`),
	}
}

func (f *richFixture) reportFact(t *testing.T, player uuid.UUID, fact string, fields map[string]json.RawMessage, key string) ledger.FactResult {
	t.Helper()
	res, err := f.ledger.ReportFact(f.ctx, ledger.FactRequest{
		PlayerID: player, Fact: fact, Fields: fields, Key: key, Reason: "test",
	})
	if err != nil {
		t.Fatalf("report %s under %q: %v", fact, key, err)
	}
	return res
}

func factTrack(t *testing.T, res ledger.FactResult, id string) ledger.TrackProgress {
	t.Helper()
	for _, tr := range res.Tracks {
		if tr.TrackID == id {
			return tr
		}
	}
	t.Fatalf("%s is missing from %+v", id, res.Tracks)
	return ledger.TrackProgress{}
}

// TestProgressFactWhenGatesEachTrack: a report that fails a condition moves nothing, `all`, `any`
// and `not` each decide over two fields, and a max track is driven by the same report.
func TestProgressFactWhenGatesEachTrack(t *testing.T) {
	f := newFactLedger(t)
	player := uuid.New()

	res := f.reportFact(t, player, "match.ended", matchFields(true, "flag", 5, 100), "match-1")
	if got := factTrack(t, res, "flag.wins"); got.Value != 1 {
		t.Errorf("flag.wins after a flag win = %d, want 1", got.Value)
	}
	if got := factTrack(t, res, "any.play"); got.Value != 1 {
		t.Errorf("any.play after a flag win = %d, want 1 (mode is flag)", got.Value)
	}
	if got := factTrack(t, res, "not.flag"); got.Value != 0 {
		t.Errorf("not.flag after a flag win = %d, want 0", got.Value)
	}

	// A ctf win with a low score matches none of all/any/not's conditions except not.
	res = f.reportFact(t, player, "match.ended", matchFields(true, "ctf", 5, 100), "match-2")
	if got := factTrack(t, res, "flag.wins"); got.Value != 1 {
		t.Errorf("flag.wins after a ctf win = %d, want 1: a non-matching mode moved it", got.Value)
	}
	if got := factTrack(t, res, "any.play"); got.Value != 1 {
		t.Errorf("any.play after a low-scoring ctf win = %d, want 1", got.Value)
	}
	if got := factTrack(t, res, "not.flag"); got.Value != 1 {
		t.Errorf("not.flag after a ctf win = %d, want 1", got.Value)
	}

	// A loss with a high score matches `any` through its second field and `not` again.
	res = f.reportFact(t, player, "match.ended", matchFields(false, "ctf", 12, 100), "match-3")
	if got := factTrack(t, res, "flag.wins"); got.Value != 1 {
		t.Errorf("flag.wins after a loss = %d, want 1", got.Value)
	}
	if got := factTrack(t, res, "any.play"); got.Value != 2 {
		t.Errorf("any.play after a 12-point ctf game = %d, want 2 (score >= 10)", got.Value)
	}
	if got := factTrack(t, res, "not.flag"); got.Value != 2 {
		t.Errorf("not.flag after a second ctf game = %d, want 2", got.Value)
	}
}

// TestProgressFactSumAccumulates: "1,000 points this week" is the sum of several reports in the
// same weekly period, and a report of zero does not reset it.
func TestProgressFactSumAccumulates(t *testing.T) {
	f := newFactLedger(t)
	player := uuid.New()

	report := func(points int, key string) ledger.TrackProgress {
		res := f.reportFact(t, player, "points.earned",
			map[string]json.RawMessage{"points": json.RawMessage(strconv.Itoa(points))}, key)
		return factTrack(t, res, "points.week")
	}

	if got := report(400, "points-1"); got.Value != 400 || got.Best != 400 {
		t.Errorf("after 400 points = %d best %d, want 400/400", got.Value, got.Best)
	}
	if got := report(700, "points-2"); got.Value != 1100 || got.Best != 1100 {
		t.Errorf("after another 700 points = %d best %d, want 1100/1100", got.Value, got.Best)
	}
	if got := report(0, "points-3"); got.Value != 1100 {
		t.Errorf("after a zero-point report = %d, want the sum unchanged at 1100", got.Value)
	}
}

// TestProgressFactMaxKeepsLargest: "your longest match" keeps the largest value across several
// reports, and a later smaller one does not replace it.
func TestProgressFactMaxKeepsLargest(t *testing.T) {
	f := newFactLedger(t)
	player := uuid.New()
	for i, duration := range []int{120, 400, 90} {
		res := f.reportFact(t, player, "match.ended", matchFields(true, "ctf", 1, duration), "max-"+strconv.Itoa(i))
		got := factTrack(t, res, "longest.match")
		want := int64(120)
		if i >= 1 {
			want = 400
		}
		if got.Value != want || got.Best != want {
			t.Errorf("after durations up to %d: value %d best %d, want %d/%d", duration, got.Value, got.Best, want, want)
		}
	}
}

// TestProgressFactIdempotentOnKey: the same report under the same key contributes once and the
// second answer is the first one's, marked replayed.
func TestProgressFactIdempotentOnKey(t *testing.T) {
	f := newFactLedger(t)
	player := uuid.New()
	fields := matchFields(true, "flag", 5, 100)

	first := f.reportFact(t, player, "match.ended", fields, "same-key")
	second := f.reportFact(t, player, "match.ended", fields, "same-key")
	if second.Replayed != true {
		t.Error("the second report was not marked replayed")
	}
	if got := factTrack(t, second, "flag.wins"); got.Value != 1 {
		t.Errorf("a replayed report moved flag.wins to %d, want 1", got.Value)
	}
	if len(second.Tracks) != len(first.Tracks) {
		t.Errorf("the replay answered %d tracks, want the original %d", len(second.Tracks), len(first.Tracks))
	}

	var rows int64
	if err := f.db.Pool.QueryRow(f.ctx, `
		SELECT count(*) FROM progress_fact WHERE player_id = $1::uuid`, player.String()).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows == 0 {
		t.Error("no progress_fact rows were written")
	}
}

// TestProgressFactConcurrentReportsContributeOnce: the same key reported by eight callers at once
// is one contribution, because the idempotency row serialises them.
func TestProgressFactConcurrentReportsContributeOnce(t *testing.T) {
	f := newFactLedger(t)
	player := uuid.New()
	fields := matchFields(true, "flag", 5, 100)

	const callers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	replayed, contributed := 0, 0
	var failures []error
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := f.ledger.ReportFact(f.ctx, ledger.FactRequest{
				PlayerID: player, Fact: "match.ended", Fields: fields, Key: "storm", Reason: "test",
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, err)
				return
			}
			if res.Replayed {
				replayed++
			} else {
				contributed++
			}
		}()
	}
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("concurrent reports failed: %v", failures)
	}
	if contributed != 1 {
		t.Errorf("%d callers contributed, want exactly 1", contributed)
	}
	if replayed != callers-1 {
		t.Errorf("%d callers replayed, want %d", replayed, callers-1)
	}

	var value int64
	if err := f.db.Pool.QueryRow(f.ctx, `
		SELECT value FROM progress_fact
		WHERE player_id = $1::uuid AND track_id = 'flag.wins'`, player.String()).Scan(&value); err != nil {
		t.Fatalf("read value: %v", err)
	}
	if value != 1 {
		t.Errorf("flag.wins after eight concurrent identical reports = %d, want 1", value)
	}
}

// TestProgressFactLifetimeClaimsEachStepOnceEver: a lifetime track over facts is a ladder the player
// climbs once; the claim arithmetic is the same one counters use, and the period "all" is what makes
// "ever" true rather than "this week".
func TestProgressFactLifetimeClaimsEachStepOnceEver(t *testing.T) {
	f := newFactLedger(t)
	player := uuid.New()

	f.reportFact(t, player, "match.ended", matchFields(true, "flag", 5, 100), "m1")
	first, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "flag.steps", Key: "c1"})
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if first.Step != 0 || first.Class != "mission.small" {
		t.Errorf("first claim = step %d class %s, want step 0 mission.small", first.Step, first.Class)
	}
	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "flag.steps", Key: "c2"}); !errors.Is(err, ledger.ErrTrackNotClaimable) {
		t.Fatalf("claiming step 1 at one win = %v, want ErrTrackNotClaimable", err)
	}

	f.reportFact(t, player, "match.ended", matchFields(true, "flag", 5, 100), "m2")
	second, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "flag.steps", Key: "c3"})
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if second.Step != 1 || second.Class != "mission.big" {
		t.Errorf("second claim = step %d class %s, want step 1 mission.big", second.Step, second.Class)
	}

	// A third win cannot reopen a non-repeating lifetime ladder: every step is claimed for ever.
	f.reportFact(t, player, "match.ended", matchFields(true, "flag", 5, 100), "m3")
	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "flag.steps", Key: "c4"}); !errors.Is(err, ledger.ErrTrackNotClaimable) {
		t.Fatalf("a third claim after the ladder ran out = %v, want ErrTrackNotClaimable", err)
	}
	if got := f.balance(t, player, "coin"); got != 50 {
		t.Errorf("coin after both rungs = %d, want 50", got)
	}
}

// TestProgressFactRefusesUnknownFactAndBadFields: an undeclared fact, an undeclared field, a missing
// declared field and a mistyped field are all refused before a transaction opens, so nothing is
// recorded for a body that was wrong.
func TestProgressFactRefusesUnknownFactAndBadFields(t *testing.T) {
	f := newFactLedger(t)
	player := uuid.New()
	good := matchFields(true, "flag", 5, 100)

	report := func(fact string, fields map[string]json.RawMessage, key string) error {
		_, err := f.ledger.ReportFact(f.ctx, ledger.FactRequest{
			PlayerID: player, Fact: fact, Fields: fields, Key: key, Reason: "test",
		})
		return err
	}

	if err := report("match.finished", good, "k1"); !errors.Is(err, ledger.ErrUnknownFact) {
		t.Errorf("an undeclared fact = %v, want ErrUnknownFact", err)
	}

	extra := matchFields(true, "flag", 5, 100)
	extra["winner"] = json.RawMessage(`"me"`)
	if err := report("match.ended", extra, "k2"); !errors.Is(err, ledger.ErrUnknownFactField) {
		t.Errorf("an undeclared field = %v, want ErrUnknownFactField", err)
	}

	missing := matchFields(true, "flag", 5, 100)
	delete(missing, "at")
	if err := report("match.ended", missing, "k3"); !errors.Is(err, ledger.ErrMissingFactField) {
		t.Errorf("a missing declared field = %v, want ErrMissingFactField", err)
	}

	wrong := matchFields(true, "flag", 5, 100)
	wrong["score"] = json.RawMessage(`"five"`)
	if err := report("match.ended", wrong, "k4"); !errors.Is(err, ledger.ErrInvalidFactField) {
		t.Errorf("a mistyped field = %v, want ErrInvalidFactField", err)
	}

	negative := map[string]json.RawMessage{"points": json.RawMessage("-5")}
	if err := report("points.earned", negative, "k5"); !errors.Is(err, ledger.ErrInvalidFactField) {
		t.Errorf("a sum measure that would drive a track negative = %v, want ErrInvalidFactField", err)
	}

	var keys int64
	if err := f.db.Pool.QueryRow(f.ctx, `
		SELECT count(*) FROM idempotency WHERE player_id = $1::uuid`, player.String()).Scan(&keys); err != nil {
		t.Fatalf("count idempotency: %v", err)
	}
	if keys != 0 {
		t.Errorf("%d idempotency rows were written for refused reports, want 0", keys)
	}
}

// TestProgressSugarStillDrivesALegacyCounterTrack is the compatibility proof: an unmodified counter
// document still reports through /progress, still answers the tracks it always did, and still pays
// a claim — while the counter itself is now the implicit fact counter.<name>.advanced.
func TestProgressSugarStillDrivesALegacyCounterTrack(t *testing.T) {
	f := newRich(t)
	player := uuid.New()

	fact, ok := f.set.Fact("counter.battle.win.advanced")
	if !ok || fact.Fields["value"] != rules.FieldInteger {
		t.Fatalf("the implicit counter fact = %+v, %v; want value:integer", fact, ok)
	}

	res, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{
		PlayerID: player, Counter: "battle.win", Delta: 1, Key: "match-1", Reason: "test",
	})
	if err != nil {
		t.Fatalf("progress: %v", err)
	}
	if len(res.Tracks) != 3 {
		t.Fatalf("the report advanced %d tracks, want 3: %+v", len(res.Tracks), res.Tracks)
	}
	for _, tr := range res.Tracks {
		if tr.Value != 1 || tr.Best != 1 {
			t.Errorf("%s = %d best %d, want 1/1", tr.TrackID, tr.Value, tr.Best)
		}
	}

	tasks, err := f.ledger.Tasks(f.ctx, player)
	if err != nil {
		t.Fatalf("Tasks: %v", err)
	}
	for _, tr := range tasks {
		if tr.TrackID == "daily.win" && tr.Value != 1 {
			t.Errorf("daily.win reads %d, want the reported 1", tr.Value)
		}
	}

	claim, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "daily.win", Key: "claim-1"})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.Class != "mission.small" || f.balance(t, player, "coin") != 10 {
		t.Errorf("claim paid %s and left %d coin, want mission.small and 10", claim.Class, f.balance(t, player, "coin"))
	}
}
