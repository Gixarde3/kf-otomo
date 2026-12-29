package rules

import (
	"strings"
	"testing"
	"time"
)

// Counter modes and the lifetime term (2026-11-03).
//
// The track machinery is the service's achievement system: a counter, a term and a ladder of steps.
// These tests cover the two things a lifetime achievement needs and a total cannot give — a period
// that never resets, and a counter whose *peak* is what a step means.

// minimalRulesDoc is the least a Set needs: a currency and one class. It is inlined rather than
// shared with the other rules tests so a change to their fixtures cannot quietly change what these
// cases prove about tracks.
const minimalRulesDoc = `{
  "currencies": ["coin"],
  "classes": {"small": [{"currency": "coin", "amount": 1}]}
}`

// loadTasks loads one economy.tasks document over minimalRulesDoc.
func loadTasks(t *testing.T, tasks string) (*Set, error) {
	t.Helper()
	return Load(map[string][]byte{
		NamespaceRules: []byte(minimalRulesDoc),
		NamespaceTasks: []byte(tasks),
	}, "1", "config")
}

// TestCounterModeDefaultsToCumulative: a track written before the field existed is cumulative, and
// so is one that says so explicitly. An omitted field is not a third mode — every track already
// published is a cumulative one, and a release that republished them all with the field added must
// not change what a single counter means.
func TestCounterModeDefaultsToCumulative(t *testing.T) {
	set, err := loadTasks(t, `{"tracks": [
	  {"id": "t.accepted", "counter": "battle.win", "term": {"kind": "daily"},
	   "steps": [{"target": 1, "class": "small"}]},
	  {"id": "t.said", "counter": "battle.loss", "counter_mode": "cumulative", "term": {"kind": "daily"},
	   "steps": [{"target": 1, "class": "small"}]}
	]}`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, id := range []string{"t.accepted", "t.said"} {
		track, ok := set.Track(id)
		if !ok {
			t.Fatalf("%s missing", id)
		}
		if track.Mode() != ModeCumulative {
			t.Errorf("%s mode = %q, want %q", id, track.Mode(), ModeCumulative)
		}
	}
	if got := set.CounterMode("battle.win"); got != ModeCumulative {
		t.Errorf("CounterMode(battle.win) = %q, want %q", got, ModeCumulative)
	}
}

// TestGaugeCounterModeLoads: a gauge track is one whose counter is set rather than added to, and the
// set answers by counter so a reporter does not have to walk the tracks to find out which route to
// call.
func TestGaugeCounterModeLoads(t *testing.T) {
	set, err := loadTasks(t, `{"tracks": [
	  {"id": "streak.peak", "counter": "battle.streak", "counter_mode": "gauge",
	   "term": {"kind": "lifetime"}, "steps": [{"target": 5, "class": "small"}]}
	]}`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := set.CounterMode("battle.streak"); got != ModeGauge {
		t.Errorf("CounterMode(battle.streak) = %q, want %q", got, ModeGauge)
	}
	if got := set.CounterMode("not.a.counter"); got != ModeCumulative {
		t.Errorf("CounterMode of an unknown counter = %q, want %q", got, ModeCumulative)
	}
}

// TestCounterModeIsValidatedAndAgreed: an unknown mode is refused, and so is a document where two
// tracks claim one counter in two modes — a counter is added to or set, never both, and resolving
// that by load order would make the meaning of a report depend on which track was read first.
func TestCounterModeIsValidatedAndAgreed(t *testing.T) {
	if _, err := loadTasks(t, `{"tracks": [
	  {"id": "t.bad", "counter": "battle.win", "counter_mode": "counter",
	   "term": {"kind": "daily"}, "steps": [{"target": 1, "class": "small"}]}
	]}`); err == nil || !strings.Contains(err.Error(), `counter_mode "counter"`) {
		t.Errorf("an unknown mode loaded: %v", err)
	}

	_, err := loadTasks(t, `{"tracks": [
	  {"id": "t.total", "counter": "battle.win", "term": {"kind": "daily"},
	   "steps": [{"target": 1, "class": "small"}]},
	  {"id": "t.streak", "counter": "battle.win", "counter_mode": "gauge",
	   "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "small"}]}
	]}`)
	if err == nil || !strings.Contains(err.Error(), "a counter is added to or set, never both") {
		t.Errorf("two modes on one counter loaded: %v", err)
	}
}

// TestLifetimeSitsBesideAPeriodicTrack: a lifetime term on a counter that already has a daily track is
// allowed, and it is the ordinary case — "3 wins today" and "500 wins ever" are two ladders over one
// counter. They must not share a row, though, or the lifetime total would be reset by the daily one.
func TestLifetimeSitsBesideAPeriodicTrack(t *testing.T) {
	set, err := loadTasks(t, `{"tracks": [
	  {"id": "mission.daily.win", "counter": "battle.win", "term": {"kind": "daily", "reset_hour": 4},
	   "steps": [{"target": 3, "class": "small"}]},
	  {"id": "mission.lifetime.win", "counter": "battle.win", "term": {"kind": "lifetime"},
	   "steps": [{"target": 500, "class": "small"}]}
	]}`)
	if err != nil {
		t.Fatalf("a lifetime and a daily track on one counter did not load: %v", err)
	}
	daily, _ := set.Track("mission.daily.win")
	lifetime, _ := set.Track("mission.lifetime.win")
	tracks := set.TracksFor("battle.win")
	if len(tracks) != 2 {
		t.Fatalf("TracksFor(battle.win) = %d tracks, want 2", len(tracks))
	}

	// The lifetime term's period is a constant, so two instants a year apart are one row — that is
	// what "never resets" means when there is no job to run.
	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := early.AddDate(1, 0, 0)
	if got := lifetime.Term.Period(early); got != "all" || lifetime.Term.Period(late) != "all" {
		t.Errorf("lifetime period = %q and %q, want \"all\" for both", got, lifetime.Term.Period(late))
	}
	if daily.Term.Period(early) == "all" || daily.Term.Period(early) == daily.Term.Period(early.AddDate(0, 0, 1)) {
		t.Errorf("the daily track's period %q does not move with the day", daily.Term.Period(early))
	}
}

// TestMeasureIsThePeakForAGauge: the number a step's target is compared against is the present value
// for a cumulative counter and the high-water mark for a gauge. A gauge that reached 5 and fell to 3
// still measures 5, which is what keeps the achievement earned after the streak ends.
func TestMeasureIsThePeakForAGauge(t *testing.T) {
	gauge := Track{ID: "streak", Counter: "battle.streak", CounterMode: ModeGauge}
	cumulative := Track{ID: "total", Counter: "battle.win"}
	if got := gauge.Measured(3, 5); got != 5 {
		t.Errorf("a gauge measuring (current 3, best 5) = %d, want 5", got)
	}
	if got := gauge.Measured(5, 5); got != 5 {
		t.Errorf("a gauge measuring (current 5, best 5) = %d, want 5", got)
	}
	if got := cumulative.Measured(3, 5); got != 3 {
		t.Errorf("a cumulative counter measuring (value 3, best 5) = %d, want 3", got)
	}
}
