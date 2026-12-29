package store_test

import (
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

// The streak measure (2026-11-04): consecutive successes counted by the platform, under the row's
// lock, instead of a game server reading the run and setting the next value.
//
// A report that wins continues the run, a report that lost with a score resets it, and anything else
// (a lost match with no score, or a report the track's `when` excludes) leaves it where it is.
const streakTasksDoc = `{
  "facts": {"match_end": {"fields": {"won": "boolean", "score": "integer"}}},
  "tracks": [
    {"id": "win_run", "on": "match_end", "when": {"field": "score", "lt": 100},
     "measure": {"streak": {"continue": {"field": "won", "eq": true},
                            "reset": {"all": [{"field": "won", "eq": false}, {"field": "score", "gt": 0}]}}},
     "term": {"kind": "lifetime"},
     "steps": [{"target": 3, "class": "small"}]},
    {"id": "auto_run", "on": "match_end",
     "measure": {"streak": {"continue": {"field": "won", "eq": true},
                            "reset": {"field": "won", "eq": false}}},
     "auto_claim": true, "term": {"kind": "lifetime"},
     "steps": [{"target": 2, "class": "small"}]}
  ]
}`

func newStreak(t *testing.T, tasks string) *autoFixture {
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
	f := &autoFixture{db: db, ctx: ctx, rec: &autoRecorder{}}
	f.now = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	f.ledger = store.NewLedger(db, func() *rules.Set { return set }, f.rec).WithClock(func() time.Time { return f.now })
	return f
}

func (f *autoFixture) row(t *testing.T, player uuid.UUID, trackID string) (int64, int64) {
	t.Helper()
	var value, best int64
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT value, best FROM progress_fact WHERE player_id = $1::uuid AND track_id = $2`,
		player.String(), trackID).Scan(&value, &best); err != nil {
		t.Fatalf("read row: %v", err)
	}
	return value, best
}

func progressFor(res ledger.FactResult, id string) ledger.TrackProgress {
	for _, tr := range res.Tracks {
		if tr.TrackID == id {
			return tr
		}
	}
	return ledger.TrackProgress{}
}

// TestStreakContinuesResetsAndKeepsTheBest: +1 on continue, 0 on reset, unchanged otherwise, with
// the peak kept and the answer carrying both numbers.
func TestStreakContinuesResetsAndKeepsTheBest(t *testing.T) {
	f := newStreak(t, streakTasksDoc)
	p := uuid.New()
	want := []struct {
		won         bool
		score       int
		value, best int64
		note        string
	}{
		{true, 0, 1, 1, "continue"},
		{true, 5, 2, 2, "continue"},
		{false, 0, 2, 2, "neither: a loss without a score is unchanged"},
		{true, 100, 2, 2, "excluded by when: unchanged though it would continue"},
		{true, 1, 3, 3, "continue to a new peak"},
		{false, 4, 0, 3, "reset keeps the peak"},
		{true, 0, 1, 3, "a new run below the peak"},
	}
	for i, w := range want {
		res := f.report(t, p, "k"+string(rune('a'+i)), w.won, w.score)
		got := progressFor(res, "win_run")
		if got.Value != w.value || got.Best != w.best {
			t.Fatalf("step %d (%s): value/best = %d/%d, want %d/%d", i, w.note, got.Value, got.Best, w.value, w.best)
		}
	}
	if v, b := f.row(t, p, "win_run"); v != 1 || b != 3 {
		t.Fatalf("stored row = %d/%d, want 1/3", v, b)
	}
}

// TestStreakStepsCompareAgainstBest: a rung reached at the peak stays reached and claimable after
// the run ends.
func TestStreakStepsCompareAgainstBest(t *testing.T) {
	f := newStreak(t, streakTasksDoc)
	p := uuid.New()
	for i := 0; i < 3; i++ {
		f.report(t, p, "w"+string(rune('a'+i)), true, 0)
	}
	f.report(t, p, "lost", false, 9)
	states, err := f.ledger.Tasks(f.ctx, p)
	if err != nil {
		t.Fatalf("Tasks: %v", err)
	}
	st := track(t, states, "win_run")
	if st.Value != 0 || st.Best != 3 || !st.Steps[0].Reached || !st.Steps[0].Claimable {
		t.Fatalf("win_run = %+v, want value 0, best 3, step reached and claimable", st)
	}
	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: p, TrackID: "win_run", Key: "c1"}); err != nil {
		t.Fatalf("claim at the peak: %v", err)
	}
	// 10 from the auto_run track's own step (a streak of 2 on the way), 10 from this claim.
	if f.coin(t, p) != 20 {
		t.Fatalf("coin = %d, want 20", f.coin(t, p))
	}
}

// TestStreakConcurrentReportsLoseNoUpdate: twenty parallel reports under distinct keys reach 20.
func TestStreakConcurrentReportsLoseNoUpdate(t *testing.T) {
	f := newStreak(t, streakTasksDoc)
	p := uuid.New()
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			won, _ := json.Marshal(true)
			zero, _ := json.Marshal(0)
			_, err := f.ledger.ReportFact(f.ctx, ledger.FactRequest{PlayerID: p, Fact: "match_end", Key: "par" + string(rune('a'+i)),
				Reason: "test", Fields: map[string]json.RawMessage{"won": won, "score": zero}})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	if v, b := f.row(t, p, "win_run"); v != n || b != n {
		t.Fatalf("after %d parallel continues: %d/%d", n, v, b)
	}
}

// TestStreakReplayIsIdempotent: re-sending a key neither extends the run nor changes the answer.
func TestStreakReplayIsIdempotent(t *testing.T) {
	f := newStreak(t, streakTasksDoc)
	p := uuid.New()
	first := f.report(t, p, "same", true, 0)
	again := f.report(t, p, "same", true, 0)
	if !again.Replayed || progressFor(again, "win_run").Value != 1 || progressFor(first, "win_run").Value != 1 {
		t.Fatalf("replay = %+v", again)
	}
	if v, _ := f.row(t, p, "win_run"); v != 1 {
		t.Fatalf("row value = %d, want 1", v)
	}
}

// TestStreakWithAutoClaimPaysOnceAtThePeak: the run reaches the target once, falls, and reaches it
// again; the step was paid the first time only.
func TestStreakWithAutoClaimPaysOnceAtThePeak(t *testing.T) {
	f := newStreak(t, streakTasksDoc)
	p := uuid.New()
	f.report(t, p, "a", true, 0)
	res := f.report(t, p, "b", true, 0)
	if got := claimsOf(res, "auto_run"); len(got) != 1 || got[0].Result != ledger.AutoClaimPaid {
		t.Fatalf("reaching 2: %+v", got)
	}
	f.report(t, p, "c", false, 0)
	f.report(t, p, "d", true, 0)
	res = f.report(t, p, "e", true, 0)
	if got := claimsOf(res, "auto_run"); len(got) != 0 {
		t.Fatalf("reaching 2 again paid %+v", got)
	}
	if f.coin(t, p) != 10 {
		t.Fatalf("coin = %d, want 10", f.coin(t, p))
	}
	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: p, TrackID: "auto_run", Key: "x"}); !errors.Is(err, ledger.ErrTrackNotClaimable) {
		t.Fatalf("claim after auto = %v", err)
	}
}
