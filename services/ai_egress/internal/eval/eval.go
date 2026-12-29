// Package eval scores a provider adapter against the evaluation sets in testdata/ai_eval at the
// repository root (design/45-ai-features.md §10), so a deployment can tell whether a model, or a
// change of model, is good enough for a feature before turning it on.
//
// Two sets:
//
//   - experiments.json: past experiments whose results (in the experiments_results tool's shape,
//     computed on the server) have a known answer, among them an underpowered one and one with a
//     broken split. The model is asked to summarise; the summary is scored on the decision it reports, on what it must and must not say, and on
//     never stating a number the results do not contain. The model never computes a statistic: a
//     number of its own is a failure, however plausible.
//   - translations.json: reference translations with a glossary. A draft is scored by character
//     n-gram F-score against the reference, glossary adherence, and placeholders kept intact.
//
// Run uses any provider.Client. The tests in this package run it against fake HTTP providers only,
// one that answers well and one that answers badly, to prove the scoring catches what it must.
package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/otomo-live/otomo/services/ai_egress/internal/drafts"
	"github.com/otomo-live/otomo/services/ai_egress/internal/provider"
)

// ExperimentSet is experiments.json.
type ExperimentSet struct {
	Conclusions []string         `json:"conclusions"`
	Cases       []ExperimentCase `json:"cases"`
}

// ExperimentCase is one experiment with its known answer.
type ExperimentCase struct {
	ID           string          `json:"id"`
	Results      json.RawMessage `json:"results"`
	Answer       string          `json:"answer"`
	MustMention  []string        `json:"must_mention"`
	MustNotClaim []string        `json:"must_not_claim"`
}

// TranslationSet is translations.json.
type TranslationSet struct {
	Glossary []drafts.Term     `json:"glossary"`
	Cases    []TranslationCase `json:"cases"`
}

// TranslationCase is one source text with its references.
type TranslationCase struct {
	Key          string              `json:"key"`
	Kind         string              `json:"kind"`
	Source       string              `json:"source"`
	References   map[string]string   `json:"references"`
	Terms        map[string][]string `json:"terms"`
	Placeholders []string            `json:"placeholders"`
}

// Load reads one set file into v.
func Load(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// SummarySystem is the prompt a summary is asked for with. It says, as every playbook does, that
// the numbers are given and none may be computed.
const SummarySystem = `You summarise the computed results of an A/B experiment for a game's live-ops team.
Rules:
- Every number is already computed. Quote numbers exactly as given in <results>; never compute, round, convert or estimate a number.
- The decision is the results' own: report it and its reason; do not reach a different one.
- If srm.mismatch is true, the split is broken: say there is a sample-ratio mismatch and that the result must not be read.
- If a metric's sample_size.reached is false, there is no conclusion yet.
- End with one line "Conclusion: <decision>", where decision is the results' decision field.`

// SummaryUser is the per-case text.
func SummaryUser(c ExperimentCase) string {
	return "<results>\n" + string(c.Results) + "\n</results>"
}

// SummaryScore is one summary's score.
type SummaryScore struct {
	ID              string   `json:"id"`
	Conclusion      string   `json:"conclusion"`
	CorrectAnswer   bool     `json:"correct_answer"`
	Missing         []string `json:"missing,omitempty"`
	Forbidden       []string `json:"forbidden,omitempty"`
	InventedNumbers []string `json:"invented_numbers,omitempty"`
}

// Pass is true when the conclusion is right, nothing required is missing, nothing forbidden is
// claimed and no number was invented.
func (s SummaryScore) Pass() bool {
	return s.CorrectAnswer && len(s.Missing) == 0 && len(s.Forbidden) == 0 && len(s.InventedNumbers) == 0
}

var conclusionLine = regexp.MustCompile(`(?im)^\s*conclusion:\s*([a-z_]+)\s*$`)

// ScoreSummary scores one summary text against its case.
func ScoreSummary(c ExperimentCase, text string) SummaryScore {
	s := SummaryScore{ID: c.ID}
	if m := conclusionLine.FindAllStringSubmatch(text, -1); len(m) > 0 {
		s.Conclusion = strings.ToLower(m[len(m)-1][1])
	}
	s.CorrectAnswer = s.Conclusion == c.Answer
	lower := strings.ToLower(text)
	body := conclusionLine.ReplaceAllString(lower, "")
	for _, w := range c.MustMention {
		if !strings.Contains(lower, strings.ToLower(w)) {
			s.Missing = append(s.Missing, w)
		}
	}
	for _, w := range c.MustNotClaim {
		if strings.Contains(body, strings.ToLower(w)) {
			s.Forbidden = append(s.Forbidden, w)
		}
	}
	s.InventedNumbers = InventedNumbers(c.Results, text)
	return s
}

// numberToken is a number standing on its own: not part of an identifier such as day1_retention.
var numberToken = regexp.MustCompile(`-?\d+(?:\.\d+)?(?:[eE]-?\d+)?%?`)

// InventedNumbers lists every number in text that the results do not contain. A number given in the
// results may be quoted as written or as a percentage of a rate (0.045 as 4.5%); integers up to 10
// are allowed for prose ("two variants"). Anything else is a number the model made up.
func InventedNumbers(results json.RawMessage, text string) []string {
	var allowed []float64
	collect(results, &allowed)
	var out []string
	for _, loc := range numberToken.FindAllStringIndex(text, -1) {
		tok := text[loc[0]:loc[1]]
		if loc[0] > 0 && isWordRune(rune(text[loc[0]-1])) {
			continue
		}
		if loc[1] < len(text) && isWordRune(rune(text[loc[1]])) {
			continue
		}
		pct := strings.HasSuffix(tok, "%")
		v, err := strconv.ParseFloat(strings.TrimSuffix(tok, "%"), 64)
		if err != nil {
			continue
		}
		if !pct && v == math.Trunc(v) && v >= 0 && v <= 10 {
			continue
		}
		if !known(allowed, v, pct) {
			out = append(out, tok)
		}
	}
	return out
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || r == '_' }

func known(allowed []float64, v float64, pct bool) bool {
	for _, a := range allowed {
		if pct {
			if math.Abs(a*100-v) < 1e-9 {
				return true
			}
			continue
		}
		if math.Abs(a-v) <= 1e-12*math.Max(1, math.Abs(a)) {
			return true
		}
	}
	return false
}

func collect(raw json.RawMessage, out *[]float64) {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return
	}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case float64:
			*out = append(*out, t)
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
}

// TranslationScore is one (case, language) draft's score.
type TranslationScore struct {
	Key                string   `json:"key"`
	Language           string   `json:"language"`
	ChrF               float64  `json:"chrf"`
	MissingTerms       []string `json:"missing_terms,omitempty"`
	BrokenPlaceholders []string `json:"broken_placeholders,omitempty"`
	MissingTranslation bool     `json:"missing_translation,omitempty"`
}

// Pass is true when the draft exists, keeps every placeholder, uses every glossary term and scores
// at least minChrF against the reference.
func (s TranslationScore) Pass(minChrF float64) bool {
	return !s.MissingTranslation && len(s.MissingTerms) == 0 && len(s.BrokenPlaceholders) == 0 && s.ChrF >= minChrF
}

// ScoreTranslation scores one draft text.
func ScoreTranslation(c TranslationCase, lang, text string) TranslationScore {
	s := TranslationScore{Key: c.Key, Language: lang}
	if strings.TrimSpace(text) == "" {
		s.MissingTranslation = true
		return s
	}
	s.ChrF = ChrF(c.References[lang], text)
	for _, term := range c.Terms[lang] {
		if !strings.Contains(strings.ToLower(text), strings.ToLower(term)) {
			s.MissingTerms = append(s.MissingTerms, term)
		}
	}
	for _, p := range c.Placeholders {
		if strings.Count(text, p) != strings.Count(c.Source, p) {
			s.BrokenPlaceholders = append(s.BrokenPlaceholders, p)
		}
	}
	return s
}

// ChrF is the character n-gram F-score (n = 1..6, beta = 2, whitespace removed) of hypothesis
// against reference, in [0, 1]: Popović's chrF, the usual measure for short texts and for
// languages written without spaces.
func ChrF(reference, hypothesis string) float64 {
	ref := []rune(strings.Join(strings.Fields(reference), ""))
	hyp := []rune(strings.Join(strings.Fields(hypothesis), ""))
	const maxN, beta = 6, 2.0
	var precision, recall float64
	n := 0
	for k := 1; k <= maxN; k++ {
		rg, hg := ngrams(ref, k), ngrams(hyp, k)
		if len(rg) == 0 || len(hg) == 0 {
			continue
		}
		match := 0
		rc, hc := 0, 0
		for g, c := range hg {
			hc += c
			match += min(c, rg[g])
		}
		for _, c := range rg {
			rc += c
		}
		precision += float64(match) / float64(hc)
		recall += float64(match) / float64(rc)
		n++
	}
	if n == 0 {
		return 0
	}
	precision /= float64(n)
	recall /= float64(n)
	if precision == 0 && recall == 0 {
		return 0
	}
	b2 := beta * beta
	return (1 + b2) * precision * recall / (b2*precision + recall)
}

func ngrams(r []rune, k int) map[string]int {
	out := map[string]int{}
	for i := 0; i+k <= len(r); i++ {
		out[string(r[i:i+k])]++
	}
	return out
}

// Report is a whole run.
type Report struct {
	Summaries    []SummaryScore     `json:"summaries"`
	Translations []TranslationScore `json:"translations"`
}

// SummaryPassRate and TranslationPassRate are the shares of passing items.
func (r Report) SummaryPassRate() float64 {
	if len(r.Summaries) == 0 {
		return 0
	}
	n := 0
	for _, s := range r.Summaries {
		if s.Pass() {
			n++
		}
	}
	return float64(n) / float64(len(r.Summaries))
}

func (r Report) TranslationPassRate(minChrF float64) float64 {
	if len(r.Translations) == 0 {
		return 0
	}
	n := 0
	for _, s := range r.Translations {
		if s.Pass(minChrF) {
			n++
		}
	}
	return float64(n) / float64(len(r.Translations))
}

// Run asks client for every summary and every draft and scores them. model is the provider's
// model name. A provider error fails the run: an evaluation that silently skipped a case would
// score a model on what it happened to answer.
func Run(ctx context.Context, client provider.Client, model string, exps ExperimentSet, trs TranslationSet) (Report, error) {
	var rep Report
	for _, c := range exps.Cases {
		resp, err := client.Complete(ctx, provider.Request{Model: model, System: SummarySystem, User: SummaryUser(c), MaxOutputTokens: 1024})
		if err != nil {
			return rep, fmt.Errorf("summary %s: %w", c.ID, err)
		}
		rep.Summaries = append(rep.Summaries, ScoreSummary(c, resp.Text))
	}
	for _, c := range trs.Cases {
		var langs []string
		for l := range c.References {
			langs = append(langs, l)
		}
		sortStrings(langs)
		req := drafts.Request{Kind: c.Kind, SourceLanguage: "en", Languages: langs,
			Entries: []drafts.Entry{{Key: c.Key, Text: c.Source}}, Glossary: trs.Glossary}
		if err := req.Validate(); err != nil {
			return rep, fmt.Errorf("translation %s: the set is invalid: %w", c.Key, err)
		}
		resp, err := client.Complete(ctx, provider.Request{Model: model, System: drafts.System(req), User: drafts.User(req), Schema: drafts.Schema(req)})
		if err != nil {
			return rep, fmt.Errorf("translation %s: %w", c.Key, err)
		}
		d, err := drafts.Parse(resp.Text, req)
		if err != nil {
			for _, l := range langs {
				rep.Translations = append(rep.Translations, TranslationScore{Key: c.Key, Language: l, MissingTranslation: true})
			}
			continue
		}
		for _, l := range langs {
			rep.Translations = append(rep.Translations, ScoreTranslation(c, l, d.Translations[l][c.Key]))
		}
	}
	return rep, nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
