// Package rules is chat.rules: the policy every instance enforces (design/24 §2, chat
// proposal §"Policy"). Length, the attachment set, whether an attachment may be sent alone, the
// retention window, the rate limit, the NG list and how long a scoped channel lives are in
// no Go constant. They come from this document, so a game changes them with a Config
// release.
//
// Two of those values have a hard bound in Parse rather than only in the JSON schema,
// because the schema is Config's and this service's own future is its own: no document may
// set a length over MaxLengthCeiling or a retention outside retentionFloor..RetentionCeiling.
// "Bounded, never forever" is the retention rule, and a bound that lives only in a schema
// one service away is not a rule this service can claim. The same numbers are in
// chat.rules/schema.json and must move together.
package rules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// The platform's own bounds on what a chat.rules document may ask for. They are generic limits
// chosen for the platform's reasons, not for any one deployment:
//
//   - MaxLengthCeiling, 1000 characters: a single message is stored as one row and fanned out
//     to every member of a channel, so an unbounded body is both an abuse vector and a
//     multiplier on fan-out cost. 1000 characters leaves room for long-form text without
//     letting one send be a large payload.
//   - RetentionCeiling, 5000 messages: the history a channel keeps is stored and trimmed on
//     every send, so it must be bounded; 5000 caps the per-channel storage and the trim
//     cost while still allowing a deep history.
//   - retentionFloor, 10 messages: below this a history is too short to be useful to a
//     member who reconnects, and the trim would run against almost every send.
//
// A deployment picks its own values inside these bounds in max_length and retention_messages.
const (
	MaxLengthCeiling  = 1000
	RetentionCeiling  = 5000
	retentionFloor    = 10
	shortestChannelIn = 60 // seconds; a channel that expires sooner is one nobody can use
)

// Rate is the per-player, per-channel token bucket. Messages refill every WindowSeconds,
// and Burst is how many may be spent at once.
type Rate struct {
	Messages      int `json:"messages"`
	WindowSeconds int `json:"window_seconds"`
	Burst         int `json:"burst"`
}

// Window is the refill window.
func (r Rate) Window() float64 { return float64(r.WindowSeconds) }

// Expiry is how long a scoped channel outlives its last message: the channel is created
// with this lifetime and every accepted send pushes it out again, so a party that is still
// talking keeps its channel and a party that has gone is swept.
type Expiry struct {
	PartySeconds int `json:"party_seconds"`
	MatchSeconds int `json:"match_seconds"`
}

// Attachments is the channel's permitted attachment list, and whether an attachment may be sent
// on its own.
//
// Closed by default: an item id that is not listed here is refused, so a typo fails loudly
// rather than storing an id nobody reads (design/29-game-boundary.md §"the three mechanisms").
// The list is item ids and nothing else — the platform knows items, not what a client draws for
// one.
type Attachments struct {
	Items []string `json:"items"`
	// WithoutText allows a message that is an attachment and no text at all.
	WithoutText bool `json:"without_text"`
}

// Rules is the whole document. It is immutable once loaded.
type Rules struct {
	MaxLength         int         `json:"max_length"`
	Attachments       Attachments `json:"attachments"`
	RetentionMessages int         `json:"retention_messages"`
	Rate              Rate        `json:"rate"`
	NGWords           []string    `json:"ng_words"`
	Expiry            Expiry      `json:"expiry"`
	// Translation is optional: absent means messages are stored and read as written. Present,
	// it says which languages every accepted text message is translated into; which engine does
	// the translating, and with what credentials, is the deployment's (CHAT_TRANSLATION_*), never
	// a document's.
	Translation *Translation `json:"translation,omitempty"`
}

// The platform's bounds on a translation block. A language list is a multiplier on every
// message's engine output, and the instructions and context are engine input paid on every
// message, so all three are bounded here as well as in the schema.
const (
	MaxTranslationLanguages    = 16
	MaxTranslationContext      = 100
	MaxTranslationInstructions = 4000
)

// Translation is what a deployment's messages are translated into.
type Translation struct {
	// Languages are the target language codes (BCP 47 tags such as "en", "pt-BR", "ja"). Which
	// one a reader sees is the adapter's decision; chat stores one text per code listed here.
	Languages []string `json:"languages"`
	// ContextMessages is how many earlier messages of the same channel are given to the engine
	// to resolve meaning. They are never translated themselves. 0 sends none.
	ContextMessages int `json:"context_messages"`
	// Instructions is the game's own text for the engine: what the game is, which proper nouns
	// to keep, the register of its chat. The platform's prompt says only how to translate.
	Instructions string `json:"instructions"`
	// Kinds limits translation to these channel kinds (global, party, match). Empty means all.
	Kinds []string `json:"kinds"`
	// RequireOptIn sends a message to the engine only when its sender has opted in (the player's
	// chat setting, PUT /api/player/chat/v1/settings). Off, a sender who has not chosen is
	// translated, which is how translation behaved before the setting existed. An explicit opt-out
	// is honoured either way (design/45-ai-features.md §7).
	RequireOptIn bool `json:"require_opt_in,omitempty"`
}

// Consents reports whether a sender's choice allows translating their message: consent is nil
// when they have not chosen.
func (t *Translation) Consents(consent *bool) bool {
	if consent != nil {
		return *consent
	}
	return t == nil || !t.RequireOptIn
}

// Translates reports whether messages in a channel of this kind are translated.
func (t *Translation) Translates(kind string) bool {
	if t == nil || len(t.Languages) == 0 {
		return false
	}
	return len(t.Kinds) == 0 || slices.Contains(t.Kinds, kind)
}

// Parse reads a document and checks what a schema cannot say. Any problem refuses the whole
// document — the loader then keeps the last good one in force — and every problem is named
// at once.
func Parse(doc []byte) (*Rules, error) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	// A misspelled key is a policy that silently is not enforced, so it is an error rather
	// than an ignored field.
	dec.DisallowUnknownFields()
	var r Rules
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("chat.rules: %w", err)
	}

	var problems []string
	check := func(ok bool, format string, args ...any) {
		if !ok {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}

	check(r.MaxLength >= 1 && r.MaxLength <= MaxLengthCeiling,
		"max_length %d is not 1 to %d", r.MaxLength, MaxLengthCeiling)
	// Below the floor a history is too short to be useful and above the ceiling it is
	// unbounded storage: nothing may configure "forever".
	check(r.RetentionMessages >= retentionFloor && r.RetentionMessages <= RetentionCeiling,
		"retention_messages %d is not %d to %d", r.RetentionMessages, retentionFloor, RetentionCeiling)
	check(r.Rate.Messages >= 1, "rate.messages %d is not at least 1", r.Rate.Messages)
	check(r.Rate.WindowSeconds >= 1, "rate.window_seconds %d is not at least 1", r.Rate.WindowSeconds)
	check(r.Rate.Burst >= 1, "rate.burst %d is not at least 1", r.Rate.Burst)
	check(r.Expiry.PartySeconds >= shortestChannelIn,
		"expiry.party_seconds %d is under %d", r.Expiry.PartySeconds, shortestChannelIn)
	check(r.Expiry.MatchSeconds >= shortestChannelIn,
		"expiry.match_seconds %d is under %d", r.Expiry.MatchSeconds, shortestChannelIn)

	seenAttachment := make(map[string]struct{}, len(r.Attachments.Items))
	for _, item := range r.Attachments.Items {
		check(strings.TrimSpace(item) != "", "attachments.items names an empty item id")
		_, dup := seenAttachment[item]
		check(!dup, "attachments.items names %q twice", item)
		seenAttachment[item] = struct{}{}
	}
	for _, word := range r.NGWords {
		check(strings.TrimSpace(word) != "", "ng_words names an empty word")
	}
	// An attachment-only send needs a list to draw from. Without one the flag could only ever
	// refuse messages, which is a configuration nobody means.
	if r.Attachments.WithoutText {
		check(len(r.Attachments.Items) > 0, "attachments.without_text is set and attachments.items is empty")
	}

	if t := r.Translation; t != nil {
		check(len(t.Languages) >= 1 && len(t.Languages) <= MaxTranslationLanguages,
			"translation.languages names %d languages, not 1 to %d", len(t.Languages), MaxTranslationLanguages)
		seenLang := make(map[string]struct{}, len(t.Languages))
		for _, lang := range t.Languages {
			check(validLanguage(lang), "translation.languages: %q is not a language tag", lang)
			_, dup := seenLang[lang]
			check(!dup, "translation.languages names %q twice", lang)
			seenLang[lang] = struct{}{}
		}
		check(t.ContextMessages >= 0 && t.ContextMessages <= MaxTranslationContext,
			"translation.context_messages %d is not 0 to %d", t.ContextMessages, MaxTranslationContext)
		check(len([]rune(t.Instructions)) <= MaxTranslationInstructions,
			"translation.instructions is longer than %d characters", MaxTranslationInstructions)
		for _, kind := range t.Kinds {
			check(kind == "global" || kind == "party" || kind == "match",
				"translation.kinds: %q is not global, party or match", kind)
		}
	}

	if len(problems) > 0 {
		return nil, errors.New("chat.rules: " + strings.Join(problems, "; "))
	}
	return &r, nil
}

// PermitsAttachment reports whether item is one of the instance's permitted attachments. An
// item outside this set is refused as attachment_unknown before any ownership is asked about:
// it is not an item this instance declares, so no inventory could hold it.
func (r *Rules) PermitsAttachment(item string) bool {
	return slices.Contains(r.Attachments.Items, item)
}

// Refusal returns the NG word body contains, or "". Matching is a case-insensitive
// substring, which is what an operator writing a list of words expects; the word is
// returned so a log line can name it without the message.
func (r *Rules) Refusal(body string) string {
	lower := strings.ToLower(body)
	for _, word := range r.NGWords {
		if strings.Contains(lower, strings.ToLower(word)) {
			return word
		}
	}
	return ""
}

// RetryAfter is how long a player whose bucket is empty waits for one token, in seconds,
// rounded up so a client that obeys it does not come back early.
func (r Rate) RetryAfter() int {
	if r.Messages < 1 {
		return 1
	}
	return int(math.Ceil(r.Window() / float64(r.Messages)))
}

// validLanguage accepts a BCP 47-shaped tag: 2-3 letters, then optional subtags of 1-8 letters
// or digits separated by '-'. It is a shape check, not a registry lookup: an engine that does
// not know a tag says so per message, and a typo here fails loudly at load.
func validLanguage(tag string) bool {
	if tag == "" || len(tag) > 35 {
		return false
	}
	for i, part := range strings.Split(tag, "-") {
		if i == 0 && (len(part) < 2 || len(part) > 3) {
			return false
		}
		if len(part) < 1 || len(part) > 8 {
			return false
		}
		for _, c := range part {
			letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
			if !letter && !(i > 0 && c >= '0' && c <= '9') {
				return false
			}
		}
	}
	return true
}
