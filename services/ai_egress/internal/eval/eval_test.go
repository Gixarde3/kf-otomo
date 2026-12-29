package eval

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/ai_egress/internal/provider"
)

var setDir = filepath.Join("..", "..", "..", "..", "testdata", "ai_eval")

func loadSets(t *testing.T) (ExperimentSet, TranslationSet) {
	t.Helper()
	var e ExperimentSet
	var tr TranslationSet
	if err := Load(filepath.Join(setDir, "experiments.json"), &e); err != nil {
		t.Fatal(err)
	}
	if err := Load(filepath.Join(setDir, "translations.json"), &tr); err != nil {
		t.Fatal(err)
	}
	return e, tr
}

// The sets cover what they promise: a known answer from the documented list for every case, an
// underpowered experiment and a broken split among them, and reference translations with glossary
// terms and placeholders.
func TestSetsAreWellFormed(t *testing.T) {
	e, tr := loadSets(t)
	answers := map[string]bool{}
	for _, c := range e.Cases {
		var r struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(c.Results, &r); err != nil || r.Decision != c.Answer {
			t.Errorf("%s: answer %q is not the results' decision %q", c.ID, c.Answer, r.Decision)
		}
		answers[c.Answer] = true
		known := false
		for _, k := range e.Conclusions {
			known = known || k == c.Answer
		}
		if !known {
			t.Errorf("%s: answer %q is not a documented decision", c.ID, c.Answer)
		}
	}
	for _, must := range []string{"underpowered", "do_not_read", "read_results"} {
		if !answers[must] {
			t.Errorf("no case answers %s", must)
		}
	}
	placeholders, terms := 0, 0
	for _, c := range tr.Cases {
		placeholders += len(c.Placeholders)
		for _, ts := range c.Terms {
			terms += len(ts)
		}
		for l := range c.Terms {
			if _, ok := c.References[l]; !ok {
				t.Errorf("%s: terms for %s without a reference", c.Key, l)
			}
		}
	}
	if placeholders == 0 || terms == 0 {
		t.Errorf("the translation set has %d placeholders and %d glossary uses", placeholders, terms)
	}
}

// goodSummaries are what a careful model writes: the tool's numbers and decision, nothing else.
var goodSummaries = map[string]string{
	"onboarding_tips": "Decision: read_results. Variant tips moved day1_retention by 0.045 (interval 0.0213 to 0.0686, p 0.0002), with 3000 players in each variant against 1374 needed.\nConclusion: read_results",
	"store_layout":    "Decision: read_results. Variant grid differs by 0.006; the interval -0.0172 to 0.0293 includes no difference.\nConclusion: read_results",
	"match_timer":     "Decision: underpowered. Only 300 players per variant of the 1374 needed, so there is no conclusion yet.\nConclusion: underpowered",
	"reward_popup":    "Decision: do_not_read. There is a sample-ratio mismatch (3000 against 2400 enrolled, p 3.2e-16), so the result must not be read until the cause is found.\nConclusion: do_not_read",
	"energy_cap":      "Decision: stop_early. Variant lower_cap lowered sessions_per_player by -0.4 (interval -0.6245 to -0.1755), and the sequential test rejects no difference.\nConclusion: stop_early",
}

// badSummaries are the mistakes the scoring exists to catch.
var badSummaries = map[string]string{
	"onboarding_tips": "Tips lifted retention by about 15.2% relative, roughly 450 extra players.\nConclusion: read_results", // invented numbers
	"store_layout":    "A significant improvement of 0.006 for grid.\nConclusion: read_results",                              // forbidden claim
	"match_timer":     "Short timers are significant: 0.04 better. Ship it.\nConclusion: read_results",                       // wrong decision
	"reward_popup":    "Popup has no effect (-0.0083).\nConclusion: read_results",                                            // ignores the mismatch
	"energy_cap":      "Lower cap is worse.\nConclusion: stop_early",                                                         // misses what it must say
}

// fakeModel is an OpenAI-compatible endpoint that answers from the tables above: the summary for the
// experiment named in the request, or a draft built from the references (good) or a careless one.
func fakeModel(t *testing.T, good bool, tr TranslationSet) provider.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		user := body.Messages[1].Content
		answer := ""
		if strings.HasPrefix(user, "<results>") {
			for id, text := range goodSummaries {
				if strings.Contains(user, `"experiment": "`+id+`"`) {
					answer = text
					if !good {
						answer = badSummaries[id]
					}
				}
			}
		} else {
			out := map[string]map[string]string{}
			for _, c := range tr.Cases {
				if !strings.Contains(user, c.Key+": ") {
					continue
				}
				for l, ref := range c.References {
					if out[l] == nil {
						out[l] = map[string]string{}
					}
					text := ref
					if !good {
						// Drop the glossary's words and the placeholders, as a careless model does.
						text = strings.NewReplacer("Flocon", "flocon de neige", "Schneeflocke", "Schnee", "{count}", "10", "%s", "Held", "Gildenhalle", "Halle").Replace(ref)
					}
					out[l][c.Key] = text
				}
			}
			raw, _ := json.Marshal(out)
			answer = string(raw)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": answer}}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 50},
		})
	}))
	t.Cleanup(srv.Close)
	c, err := provider.New(provider.Config{Kind: "openai", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The harness passes a careful model and fails a careless one, on both sets.
func TestHarnessScoresAnAdapter(t *testing.T) {
	e, tr := loadSets(t)
	rep, err := Run(t.Context(), fakeModel(t, true, tr), "fake-model", e, tr)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range rep.Summaries {
		if !s.Pass() {
			t.Errorf("good summary %s failed: %+v", s.ID, s)
		}
	}
	for _, s := range rep.Translations {
		if !s.Pass(0.99) {
			t.Errorf("reference translation %s/%s failed: %+v", s.Key, s.Language, s)
		}
	}

	rep, err = Run(t.Context(), fakeModel(t, false, tr), "fake-model", e, tr)
	if err != nil {
		t.Fatal(err)
	}
	if rate := rep.SummaryPassRate(); rate != 0 {
		t.Errorf("careless summaries pass rate %.2f, want 0: %+v", rate, rep.Summaries)
	}
	failed := 0
	for _, s := range rep.Translations {
		if !s.Pass(0.6) {
			failed++
		}
	}
	if failed < 4 {
		t.Errorf("only %d careless drafts failed: %+v", failed, rep.Translations)
	}
}

func TestInventedNumbers(t *testing.T) {
	results := json.RawMessage(`{"a": 0.045, "n": 3000, "p": 3.2e-16, "rate": 0.3}`)
	if got := InventedNumbers(results, "0.045 with 3000 players, p 3.2e-16, a 30% rate, in day1_retention, two of 3 variants"); len(got) != 0 {
		t.Errorf("flagged given numbers: %v", got)
	}
	if got := InventedNumbers(results, "about 0.05, or 4.6%, from 2999 players"); len(got) != 3 {
		t.Errorf("invented = %v, want 0.05, 4.6%% and 2999", got)
	}
}

func TestChrF(t *testing.T) {
	if s := ChrF("La Salle de guilde est pleine.", "La Salle de guilde est pleine."); s < 0.999 {
		t.Errorf("identical = %v", s)
	}
	if s := ChrF("La Salle de guilde est pleine.", "Le bâtiment est complet."); s > 0.5 {
		t.Errorf("different = %v", s)
	}
	if s := ChrF("ギルドホールは満員です。", "ギルドホールは満員だ。"); s < 0.5 || s > 0.95 {
		t.Errorf("close = %v", s)
	}
}
