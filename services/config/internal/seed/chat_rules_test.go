package seed_test

import (
	"encoding/json"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/seed"
)

// TestChatRulesSeed pins the seeded chat policy: it loads through seed.Load, the draft it carries
// validates against the schema beside it, and the values are the ones a fresh instance starts
// from. A seed nobody reads is worse than no seed, so the document is decoded and its members are
// asserted rather than left to the draft's own validity.
//
// The shape here is the chat service's decoder's, not a document written from the game's side: the
// service reads this namespace with DisallowUnknownFields, so a member it does not know is a
// start-up refusal rather than an ignored line. The seed staging carried before this branch is the
// case that proves it — a document for the same namespace, in another service's vocabulary and
// with members this one never reads, which the unknown-key cases below refuse.
func TestChatRulesSeed(t *testing.T) {
	namespaces, err := seed.Load(seed.FS)
	if err != nil {
		t.Fatalf("Load(embedded): %v", err)
	}

	var rules *seed.Namespace
	for i := range namespaces {
		if namespaces[i].Name == "chat.rules" {
			rules = &namespaces[i]
		}
	}
	if rules == nil {
		t.Fatalf("Load returned %v, no chat.rules", namespaceNames(namespaces))
	}

	// Server-only: a policy document for one instance must never reach a client manifest, or a
	// client could be told a limit the server does not enforce.
	if rules.Audience != "server" {
		t.Errorf("audience = %q, want server", rules.Audience)
	}

	// Validate what Load returned, not the files on disk again: this is the pair the store would
	// be handed, and it is the one that has to agree.
	compiled, err := schema.Compile(rules.Schema)
	if err != nil {
		t.Fatalf("Compile(chat.rules): %v", err)
	}
	if issues, err := schema.Validate(compiled, rules.Draft); err != nil {
		t.Fatalf("Validate(chat.rules): %v", err)
	} else if len(issues) > 0 {
		t.Fatalf("seeded draft: %s: %s", issues[0].Pointer, issues[0].Message)
	}

	var doc struct {
		MaxLength         int `json:"max_length"`
		RetentionMessages int `json:"retention_messages"`
		Attachments       struct {
			Items       []string `json:"items"`
			WithoutText bool     `json:"without_text"`
		} `json:"attachments"`
		Rate struct {
			Messages      int `json:"messages"`
			WindowSeconds int `json:"window_seconds"`
			Burst         int `json:"burst"`
		} `json:"rate"`
		NGWords []string `json:"ng_words"`
		Expiry  struct {
			PartySeconds int `json:"party_seconds"`
			MatchSeconds int `json:"match_seconds"`
		} `json:"expiry"`
	}
	if err := json.Unmarshal(rules.Draft, &doc); err != nil {
		t.Fatalf("unmarshal draft: %v", err)
	}

	// The seeded values are neutral examples inside the platform's bounds, not a recommendation
	// and not any game's numbers; a project replaces them in its own draft.
	if doc.MaxLength != 200 {
		t.Errorf("max_length = %d, want the example 200", doc.MaxLength)
	}
	if doc.RetentionMessages != 500 {
		t.Errorf("retention_messages = %d, want the example 500", doc.RetentionMessages)
	}
	// Empty is the seeded state and it is a decision, not an omission: the platform does not know
	// which items a game draws, so it permits none until that game names its own. An attachment
	// nobody declared is refused as attachment_unknown before any other service is asked.
	if len(doc.Attachments.Items) != 0 {
		t.Errorf("attachments.items = %v, want empty", doc.Attachments.Items)
	}
	// False: a message carries text. An instance whose items are decorative can flip this, but
	// the seeded policy does not let an attachment be the whole message.
	if doc.Attachments.WithoutText {
		t.Error("attachments.without_text = true, want false")
	}
	if doc.Rate.Messages != 5 || doc.Rate.WindowSeconds != 10 || doc.Rate.Burst != 5 {
		t.Errorf("rate = %d per %ds, burst %d; want 5 per 10s, burst 5",
			doc.Rate.Messages, doc.Rate.WindowSeconds, doc.Rate.Burst)
	}
	// Empty is "no filtering configured". A seed that shipped words would be the platform
	// filtering a game's language on its behalf.
	if len(doc.NGWords) != 0 {
		t.Errorf("ng_words = %v, want empty", doc.NGWords)
	}
	if doc.Expiry.PartySeconds != 86400 || doc.Expiry.MatchSeconds != 3600 {
		t.Errorf("expiry = %ds party, %ds match; want 86400 and 3600",
			doc.Expiry.PartySeconds, doc.Expiry.MatchSeconds)
	}

	// A document published before the example changed (a length of 140, say) is still inside the
	// platform's bounds and must keep validating.
	{
		var old map[string]any
		if err := json.Unmarshal(rules.Draft, &old); err != nil {
			t.Fatalf("unmarshal draft: %v", err)
		}
		old["max_length"] = 140
		raw, _ := json.Marshal(old)
		if issues, err := schema.Validate(compiled, raw); err != nil || len(issues) > 0 {
			t.Errorf("a document with max_length 140 no longer validates: %v %v", issues, err)
		}
	}

	// The mistakes an operator can make in the admin UI, refused at save rather than discovered by
	// a message the chat service will not accept.
	cases := []struct {
		name   string
		mutate func(d map[string]any)
	}{
		{"unknown top-level key", func(d map[string]any) { d["channels"] = map[string]any{} }},
		// The shape staging seeded before this branch: a different key for the same idea and a
		// member the chat service does not decode. Refused at save, which is where an operator
		// should meet it, rather than ignored until a message is sent.
		{"the previous document's shape", func(d map[string]any) {
			delete(d, "attachments")
			d["filter"] = map[string]any{"ng_words": []any{}}
		}},
		{"missing attachments", func(d map[string]any) { delete(d, "attachments") }},
		{"missing ng_words", func(d map[string]any) { delete(d, "ng_words") }},
		{"message length zero", func(d map[string]any) { d["max_length"] = 0 }},
		{"message length past the ceiling", func(d map[string]any) { d["max_length"] = 1001 }},
		{"retention past the ceiling", func(d map[string]any) { d["retention_messages"] = 5001 }},
		{"retention under the floor", func(d map[string]any) { d["retention_messages"] = 9 }},
		{"duplicate attachment", func(d map[string]any) {
			obj(d, "attachments")["items"] = []any{"item.1", "item.1"}
		}},
		{"empty attachment id", func(d map[string]any) {
			obj(d, "attachments")["items"] = []any{""}
		}},
		{"without_text not a boolean", func(d map[string]any) {
			obj(d, "attachments")["without_text"] = "yes"
		}},
		{"rate window zero", func(d map[string]any) { obj(d, "rate")["window_seconds"] = 0 }},
		{"burst below one", func(d map[string]any) { obj(d, "rate")["burst"] = 0 }},
		{"empty NG word", func(d map[string]any) { d["ng_words"] = []any{""} }},
		{"a match channel that outlives a party's", func(d map[string]any) {
			obj(d, "expiry")["match_seconds"] = 30
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(rules.Draft, &doc); err != nil {
				t.Fatalf("unmarshal draft: %v", err)
			}
			tc.mutate(doc)
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			issues, err := schema.Validate(compiled, raw)
			if err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if len(issues) == 0 {
				t.Errorf("schema accepted %s", raw)
			}
		})
	}
}
