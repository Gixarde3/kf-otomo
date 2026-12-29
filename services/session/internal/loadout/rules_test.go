package loadout

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

// referenceSchema is the version 1 schema this package publishes. A game can
// copy it into its Config document, so the tests use it as one.
func referenceSchema(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("schema/loadout.v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// rulesJSON builds a Namespace document: the active version and a schema per version.
func rulesJSON(active int, versions map[int]string) string {
	keys := make([]int, 0, len(versions))
	for v := range versions {
		keys = append(keys, v)
	}
	sort.Ints(keys)
	parts := make([]string, 0, len(keys))
	for _, v := range keys {
		parts = append(parts, fmt.Sprintf("%q:%s", fmt.Sprint(v), versions[v]))
	}
	return fmt.Sprintf(`{"active_version":%d,"versions":{%s}}`, active, strings.Join(parts, ","))
}

// mustRules parses a rules document or fails the test.
func mustRules(t *testing.T, doc string) *Rules {
	t.Helper()
	r, err := ParseRules([]byte(doc))
	if err != nil {
		t.Fatalf("rules did not parse: %v\n%s", err, doc)
	}
	return r
}

// Two small schemas for an imaginary game, so the tests show what a game's own rules
// decide. Neither is known to the package.
const (
	gameV1 = `{"type":"object","required":["schema_version","identity","slots","stats"],"properties":{"schema_version":{"const":1},"revision":{"type":"integer"},"identity":{"type":"object"},"slots":{"type":"object","properties":{"primary":{"enum":["short_bow","staff"]}}},"stats":{"type":"object","properties":{"health":{"type":"number","maximum":200}}}}}`
	gameV2 = `{"type":"object","required":["schema_version","stats"],"properties":{"schema_version":{"const":2},"stats":{"type":"object","required":["mana"]}}}`
)

func TestParseRulesAcceptsSeveralVersions(t *testing.T) {
	r := mustRules(t, rulesJSON(2, map[int]string{1: referenceSchema(t), 2: gameV2}))
	if r.Active() != 2 {
		t.Fatalf("Active() = %d, want 2", r.Active())
	}
	if got := fmt.Sprint(r.Versions()); got != "[1 2]" {
		t.Fatalf("Versions() = %s, want [1 2]", got)
	}
}

func TestParseRulesRefusesABadDocument(t *testing.T) {
	ref := referenceSchema(t)
	cases := []struct {
		name string
		doc  string
		want string // part of the error, "" for any
	}{
		{"not JSON", `{`, "not valid JSON"},
		{"duplicate member", `{"active_version":1,"active_version":1,"versions":{"1":` + ref + `}}`, "not valid JSON"},
		{"unknown member", `{"active_version":1,"versions":{"1":` + ref + `},"extra":true}`, "expected shape"},
		{"no versions", `{"active_version":1,"versions":{}}`, "no versions"},
		{"active version not defined", `{"active_version":2,"versions":{"1":` + ref + `}}`, "active_version 2"},
		{"active version missing", `{"versions":{"1":` + ref + `}}`, "active_version 0"},
		{"version zero", `{"active_version":0,"versions":{"0":` + ref + `}}`, "whole number from 1"},
		{"version with a leading zero", `{"active_version":1,"versions":{"01":` + ref + `}}`, "whole number from 1"},
		{"version not a number", `{"active_version":1,"versions":{"one":` + ref + `}}`, "whole number from 1"},
		{"schema is not an object", `{"active_version":1,"versions":{"1":true}}`, "JSON object"},
		{"schema does not compile", `{"active_version":1,"versions":{"1":{"type":"nonsense"}}}`, "does not compile"},
		{"external reference", `{"active_version":1,"versions":{"1":{"$ref":"https://example.com/s.json"}}}`, "not allowed"},
		{"file reference", `{"active_version":1,"versions":{"1":{"$ref":"file:///etc/passwd"}}}`, "not allowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ParseRules([]byte(tc.doc))
			if err == nil {
				t.Fatalf("ParseRules accepted it: %+v", r)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}
