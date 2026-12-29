package mcp

import (
	"strings"
	"testing"
)

// TestLiveOpsPlaybooks: every playbook forbids computing statistics, makes every proposal state
// what changes, the expected effect and the rollback, sends changes through a proposal, and
// carries the safety rules.
func TestLiveOpsPlaybooks(t *testing.T) {
	want := map[string]map[string]string{
		"weekly-liveops-review":   {},
		"plan-an-event":           {"goal": "a weekend double-reward event"},
		"investigate-crash-spike": {"since": "2026-11-20T00:00:00Z"},
	}
	found := 0
	for _, p := range prompts {
		args, ok := want[p.Name]
		if !ok {
			continue
		}
		found++
		text := p.Body("production", "production", args)
		for _, must := range []string{
			"Never compute a statistic yourself",
			"what changes", "the effect you expect", "how to roll it back",
			"config_proposals_create",
			"You may not change code",
			"PRODUCTION", "dry_run=true",
		} {
			if !strings.Contains(text, must) {
				t.Errorf("%s lacks %q", p.Name, must)
			}
		}
	}
	if found != len(want) {
		t.Fatalf("found %d of %d playbooks", found, len(want))
	}
}
