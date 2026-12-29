package rules_test

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/chat/internal/rules"
)

// doc is a complete, valid document; each test changes one thing in it.
const doc = `{
  "max_length": 140,
  "attachments": {"items": ["item.attachment.1", "item.attachment.2"], "without_text": true},
  "retention_messages": 500,
  "rate": {"messages": 5, "window_seconds": 10, "burst": 5},
  "ng_words": ["forbidden", "BadWord"],
  "expiry": {"party_seconds": 86400, "match_seconds": 3600}
}`

func mustParse(t *testing.T, text string) *rules.Rules {
	t.Helper()
	r, err := rules.Parse([]byte(text))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return r
}

// TestParseAcceptsTheShippedShape is the document as an operator writes it.
func TestParseAcceptsTheShippedShape(t *testing.T) {
	r := mustParse(t, doc)
	if r.MaxLength != 140 || r.RetentionMessages != 500 {
		t.Errorf("limits = %d / %d", r.MaxLength, r.RetentionMessages)
	}
	if !r.PermitsAttachment("item.attachment.1") {
		t.Error("a listed attachment is not permitted")
	}
	if r.PermitsAttachment("item.attachment.9") {
		t.Error("an unlisted attachment is permitted")
	}
	if got := r.Refusal("say BADWORD now"); got != "BadWord" {
		t.Errorf("NG hit = %q, want the word from the list", got)
	}
	if got := r.Refusal("say nothing"); got != "" {
		t.Errorf("NG hit = %q on a clean message", got)
	}
	if got := r.Rate.RetryAfter(); got != 2 {
		t.Errorf("RetryAfter = %d, want 2 for five per ten seconds", got)
	}
}

// TestParseRefusesWhatNoInstanceMayConfigure: the two ceilings are this service's own, and they
// are what makes "nothing may configure forever" true rather than a comment.
func TestParseRefusesWhatNoInstanceMayConfigure(t *testing.T) {
	cases := map[string]string{
		"a length over the ceiling":      strings.Replace(doc, `"max_length": 140`, `"max_length": 1001`, 1),
		"a retention over the ceiling":   strings.Replace(doc, `"retention_messages": 500`, `"retention_messages": 5001`, 1),
		"a retention under the floor":    strings.Replace(doc, `"retention_messages": 500`, `"retention_messages": 9`, 1),
		"no rate window":                 strings.Replace(doc, `"window_seconds": 10`, `"window_seconds": 0`, 1),
		"a burst of zero":                strings.Replace(doc, `"burst": 5`, `"burst": 0`, 1),
		"a channel that expires at once": strings.Replace(doc, `"match_seconds": 3600`, `"match_seconds": 5`, 1),
		"a duplicated attachment":        strings.Replace(doc, `"item.attachment.2"`, `"item.attachment.1"`, 1),
		"an empty NG word":               strings.Replace(doc, `"forbidden"`, `""`, 1),
		"an attachment-only send with no permitted items": strings.Replace(doc,
			`"attachments": {"items": ["item.attachment.1", "item.attachment.2"], "without_text": true}`,
			`"attachments": {"items": [], "without_text": true}`, 1),
		// A misspelled key is a rule that silently is not enforced, so it is refused rather than
		// ignored.
		"an unknown key": strings.Replace(doc, `"max_length"`, `"max_lenght"`, 1),
	}
	for name, text := range cases {
		if _, err := rules.Parse([]byte(text)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestParseNamesEveryProblemAtOnce: an operator fixing a document gets the whole list rather than
// one item per deploy.
func TestParseNamesEveryProblemAtOnce(t *testing.T) {
	broken := strings.Replace(doc, `"max_length": 140`, `"max_length": 1500`, 1)
	broken = strings.Replace(broken, `"retention_messages": 500`, `"retention_messages": 9000`, 1)
	_, err := rules.Parse([]byte(broken))
	if err == nil {
		t.Fatal("a doubly broken document was accepted")
	}
	if !strings.Contains(err.Error(), "max_length") || !strings.Contains(err.Error(), "retention_messages") {
		t.Errorf("error does not name both problems: %v", err)
	}
}

// TestParseAcceptsTheBoundsThemselves: the ceilings and the floor are inclusive.
func TestParseAcceptsTheBoundsThemselves(t *testing.T) {
	for name, text := range map[string]string{
		"the longest length":   strings.Replace(doc, `"max_length": 140`, `"max_length": 1000`, 1),
		"the deepest history":  strings.Replace(doc, `"retention_messages": 500`, `"retention_messages": 5000`, 1),
		"the shortest history": strings.Replace(doc, `"retention_messages": 500`, `"retention_messages": 10`, 1),
	} {
		if _, err := rules.Parse([]byte(text)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestParseTranslationBlock: the block is optional, bounded, and its language codes are tags.
func TestParseTranslationBlock(t *testing.T) {
	with := func(block string) string {
		return strings.TrimSuffix(strings.TrimSpace(doc), "}") + `, "translation": ` + block + `}`
	}
	r := mustParse(t, with(`{"languages": ["en", "pt-BR", "ja"], "context_messages": 20, "instructions": "a sports game", "kinds": ["global"]}`))
	if r.Translation == nil || len(r.Translation.Languages) != 3 || !r.Translation.Translates("global") || r.Translation.Translates("party") {
		t.Fatalf("translation = %+v", r.Translation)
	}
	if mustParse(t, doc).Translation.Translates("global") {
		t.Error("a document without the block translates")
	}
	for name, block := range map[string]string{
		"no languages":   `{"languages": [], "context_messages": 0, "instructions": ""}`,
		"bad tag":        `{"languages": ["english!"], "context_messages": 0, "instructions": ""}`,
		"duplicate":      `{"languages": ["en", "en"], "context_messages": 0, "instructions": ""}`,
		"context":        `{"languages": ["en"], "context_messages": 101, "instructions": ""}`,
		"kind":           `{"languages": ["en"], "context_messages": 0, "instructions": "", "kinds": ["lobby"]}`,
		"instructions":   `{"languages": ["en"], "context_messages": 0, "instructions": "` + strings.Repeat("x", 4001) + `"}`,
		"unknown member": `{"languages": ["en"], "context_messages": 0, "instructions": "", "engine": "x"}`,
	} {
		if _, err := rules.Parse([]byte(with(block))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
