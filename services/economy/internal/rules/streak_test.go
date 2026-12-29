package rules

import (
	"strings"
	"testing"
)

const streakFacts = `"facts": {"match_end": {"fields": {"won": "boolean", "score": "integer"}}}`

func streakTrack(measure string) string {
	return `{` + streakFacts + `, "tracks": [{"id": "win_run", "on": "match_end", "measure": ` + measure + `,
	  "term": {"kind": "lifetime"}, "steps": [{"target": 3, "class": "small"}]}]}`
}

// TestStreakMeasureLoadsAndSteps: a streak decides continue, then reset, else unchanged, and a
// streak track is measured against its peak.
func TestStreakMeasureLoadsAndSteps(t *testing.T) {
	set, err := loadTasks(t, streakTrack(`{"streak": {"continue": {"field": "won", "eq": true},
	  "reset": {"all": [{"field": "won", "eq": false}, {"field": "score", "gt": 0}]}}}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	track, _ := set.Track("win_run")
	if !track.Streaks() || track.Measure.Kind() != "streak" {
		t.Fatalf("track = %+v", track)
	}
	if got := track.Measured(1, 4); got != 4 {
		t.Errorf("Measured(1,4) = %d, want the peak 4", got)
	}
	values := func(won bool, score int64) Values {
		return Values{"won": {Type: FieldBoolean, Bool: won}, "score": {Type: FieldInteger, Int: score}}
	}
	for _, c := range []struct {
		v    Values
		want int
	}{
		{values(true, 0), StreakContinue},
		{values(false, 3), StreakReset},
		{values(false, 0), StreakUnchanged},
	} {
		if got := track.Measure.Streak.Step(c.v); got != c.want {
			t.Errorf("Step(%v) = %d, want %d", c.v, got, c.want)
		}
	}
	// Both conditions holding continues.
	both, err := loadTasks(t, streakTrack(`{"streak": {"continue": {"field": "score", "gte": 0}, "reset": {"field": "score", "gte": 0}}}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	bt, _ := both.Track("win_run")
	if bt.Measure.Streak.Step(values(true, 1)) != StreakContinue {
		t.Error("overlapping conditions did not continue")
	}
}

// TestStreakMeasureIsValidated: same grammar and validator as `when`, against the fact's fields, and
// exactly one measure.
func TestStreakMeasureIsValidated(t *testing.T) {
	for name, c := range map[string]struct{ measure, want string }{
		"unknown field": {`{"streak": {"continue": {"field": "nope", "eq": true}, "reset": {"field": "won", "eq": false}}}`, "nope"},
		"wrong type":    {`{"streak": {"continue": {"field": "won", "eq": "yes"}, "reset": {"field": "won", "eq": false}}}`, "literal"},
		"in reset":      {`{"streak": {"continue": {"field": "won", "eq": true}, "reset": {"field": "score", "eq": true}}}`, "literal"},
		"no reset":      {`{"streak": {"continue": {"field": "won", "eq": true}}}`, "reset"},
		"no continue":   {`{"streak": {"reset": {"field": "won", "eq": true}}}`, "continue"},
		"unknown key":   {`{"streak": {"continue": {"field": "won", "eq": true}, "reset": {"field": "won", "eq": false}, "extra": 1}}`, "extra"},
		"two measures":  {`{"count": 1, "streak": {"continue": {"field": "won", "eq": true}, "reset": {"field": "won", "eq": false}}}`, "exactly one"},
		"empty streak":  {`{"streak": null}`, "exactly one"},
	} {
		_, err := loadTasks(t, streakTrack(c.measure))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want a refusal mentioning %q", name, err, c.want)
		}
	}
}
