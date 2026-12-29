package api

import (
	"os"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/rules"
)

// TestOpenAPIListsThePlayerProfileRoutes: openapi/player-profile.yaml describes every profile
// route the service serves, the rule names a refusal can carry, next_rename_at and the
// profile.renamed event, so the spec cannot drift from the handlers unnoticed.
func TestOpenAPIListsThePlayerProfileRoutes(t *testing.T) {
	raw, err := os.ReadFile("../../openapi/player-profile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	spec := strings.ReplaceAll(string(raw), "\r\n", "\n")

	profileRoutes := map[string]bool{"/me/init": true, "/me": true, "/names/check": true}
	found := 0
	for _, r := range Routes() {
		path, ok := strings.CutPrefix(r.Path, PlayerPrefix)
		if !ok || !profileRoutes[path] {
			continue
		}
		found++
		if !strings.Contains(spec, "\n  "+path+":\n") || !strings.Contains(spec, strings.ToLower(r.Method)+":") {
			t.Errorf("%s %s is not in openapi/player-profile.yaml", r.Method, path)
		}
	}
	if found != 4 {
		t.Errorf("found %d profile routes in Routes(), want 4 (POST /me/init, GET and PATCH /me, GET /names/check)", found)
	}
	for _, want := range []string{
		rules.RuleRequired, rules.RuleEncoding, rules.RuleLength, rules.RuleCharacters, rules.RuleReserved,
		"next_rename_at", "retry_after_seconds", events.TypeProfileRenamed,
	} {
		if !strings.Contains(spec, want) {
			t.Errorf("openapi/player-profile.yaml does not mention %q", want)
		}
	}
}
