package rules

import (
	"strings"
	"testing"
)

const autoClaimFacts = `"facts": {"match_end": {"fields": {"won": "boolean", "score": "integer"}}}`

// TestAutoClaimIsABool: a track may say auto_claim true or false, and anything else is a refused
// document rather than a value that is silently read as false.
func TestAutoClaimIsABool(t *testing.T) {
	set, err := loadTasks(t, `{`+autoClaimFacts+`, "tracks": [
	  {"id": "weekly_goal", "on": "match_end", "auto_claim": true, "term": {"kind": "weekly"},
	   "steps": [{"target": 3, "class": "small"}]},
	  {"id": "explicit_off", "on": "match_end", "auto_claim": false, "term": {"kind": "weekly"},
	   "steps": [{"target": 3, "class": "small"}]},
	  {"id": "absent", "on": "match_end", "term": {"kind": "weekly"},
	   "steps": [{"target": 3, "class": "small"}]}
	]}`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for id, want := range map[string]bool{"weekly_goal": true, "explicit_off": false, "absent": false} {
		track, ok := set.Track(id)
		if !ok || track.AutoClaim != want {
			t.Errorf("%s: AutoClaim = %v (found %v), want %v", id, track.AutoClaim, ok, want)
		}
	}
	for _, bad := range []string{`"yes"`, `1`, `[]`} {
		_, err := loadTasks(t, `{`+autoClaimFacts+`, "tracks": [
		  {"id": "weekly_goal", "on": "match_end", "auto_claim": `+bad+`, "term": {"kind": "weekly"},
		   "steps": [{"target": 3, "class": "small"}]}]}`)
		if err == nil || !strings.Contains(err.Error(), "auto_claim") {
			t.Errorf("auto_claim %s: err = %v, want a refusal naming auto_claim", bad, err)
		}
	}
}
