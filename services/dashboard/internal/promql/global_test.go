package promql

import (
	"regexp"
	"testing"
)

// TestGlobalGaugesAreNeverSummed: a gauge every copy of its service sets to the same
// global number is read with max over copies, so no template or overview query sums it
// (design/38-replica-audit.md §6). A sum would read three copies as three times the truth.
func TestGlobalGaugesAreNeverSummed(t *testing.T) {
	queries := map[string]string{}
	for _, tpl := range catalogue {
		queries["template "+tpl.Name] = tpl.Query
	}
	for _, q := range overviewBatch {
		queries["overview "+q.Name] = q.Query
	}
	seen := map[string]bool{}
	for _, gauge := range GlobalGauges {
		summed := regexp.MustCompile(`\bsum\s*(?:(?:by|without)\s*\([^)]*\)\s*)?\(\s*` + regexp.QuoteMeta(gauge) + `\b`)
		named := regexp.MustCompile(`\b` + regexp.QuoteMeta(gauge) + `\b`)
		for where, q := range queries {
			if named.MatchString(q) {
				seen[gauge] = true
			}
			if summed.MatchString(q) {
				t.Errorf("%s sums the global gauge %s: %s", where, gauge, q)
			}
		}
	}
	// The two the Dashboard reads today, so the check above is not vacuous.
	for _, gauge := range []string{"otomo_online_players", "matchmaker_queue_depth"} {
		if !seen[gauge] {
			t.Errorf("no query reads %s any more; update this test", gauge)
		}
	}
	if q := `sum by (pool) (matchmaker_queue_depth{service="x"})`; !regexp.MustCompile(`\bsum\s*(?:(?:by|without)\s*\([^)]*\)\s*)?\(\s*matchmaker_queue_depth\b`).MatchString(q) {
		t.Fatal("the sum pattern does not match a summed query")
	}
}
