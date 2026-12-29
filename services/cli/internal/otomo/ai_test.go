package otomo_test

import (
	"testing"
)

// A localization draft sends the texts with the game's glossary, says that nothing is published,
// and in a dry run sends nothing at all.
func TestLocalizationDraftSendsTheGlossaryAndPublishesNothing(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	h.srv.Lock()
	h.srv.Drafts["localization.glossary"] = map[string]any{"namespace": "localization.glossary", "revision": 1,
		"document": map[string]any{"source_language": "en", "terms": []any{map[string]any{"term": "Snowflake", "translations": map[string]any{"fr": "Flocon"}}}}}
	h.srv.Unlock()

	entries := `{"title":"Winter event","body":"Collect snowflakes"}`
	code, env := h.run("ai", "localization", "draft", "--kind", "announcement", "--languages", "fr", "--entries", entries, "--env", "staging", "--dry-run")
	if code != 0 || !env.OK || !env.DryRun {
		t.Fatalf("dry run: code %d env %+v", code, env)
	}
	for _, w := range h.srv.Writes() {
		if w.Path == "/api/admin/ai/localization/drafts" {
			t.Fatal("a dry run reached the AI service")
		}
	}

	code, env = h.run("ai", "localization", "draft", "--kind", "announcement", "--languages", "fr", "--entries", entries, "--env", "staging")
	if code != 0 || !env.OK {
		t.Fatalf("code %d env %+v", code, env)
	}
	got, _ := env.Result["received"].(map[string]any)
	if got["source_language"] != "en" || got["kind"] != "announcement" {
		t.Fatalf("sent %v", got)
	}
	if g, _ := got["glossary"].([]any); len(g) != 1 {
		t.Errorf("the glossary did not go with the texts: %v", got)
	}
	if e, _ := got["entries"].([]any); len(e) != 2 {
		t.Errorf("entries sent: %v", got["entries"])
	}
	if next, _ := env.Result["next"].(string); next == "" {
		t.Error("the result does not say how the draft becomes a change")
	}
}

func TestAIStatusIsARead(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("viewer", true))
	code, env := h.run("ai", "status", "--env", "staging")
	if code != 0 || !env.OK || env.Result["enabled"] != false {
		t.Fatalf("code %d env %+v", code, env)
	}
}
