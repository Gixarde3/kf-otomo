package otomo

import (
	"context"
	"net/http"
	"sort"
)

// The AI egress service's staff surface (design/45-ai-features.md), at /api/admin/ai.
const aiBase = "/api/admin/ai"

// GlossaryNamespace is the config namespace the localization-draft tool reads the game's terms from.
const GlossaryNamespace = "localization.glossary"

// glossaryDoc is the localization.glossary document.
type glossaryDoc struct {
	SourceLanguage string `json:"source_language"`
	Terms          []any  `json:"terms"`
}

func aiCommands() []*Command {
	return []*Command{
		{
			Name: "ai.status", Summary: "Show whether AI features are on, and today's spending",
			Help:     "The master switch, the kill switch, each AI feature with its model, daily budget and what it has spent today, and your own role's budget. Read-only. AI features are off unless the operator turned them on.",
			Examples: []string{"otomo ai status --env staging"},
			MinRole:  "viewer", Idempotent: true,
			Run: func(ctx context.Context, x *Exec, _ Args) (any, error) {
				return x.GetRaw(ctx, aiBase+"/status", nil)
			},
		},
		{
			Name: "ai.localization.draft", Summary: "Draft translations of an announcement or string-table entries",
			Help: "Sends the texts, with the game's glossary (the localization.glossary namespace), to the AI egress service and returns a draft translation per language. It changes nothing players receive: it spends from your role's daily AI budget, and the draft is only a starting point. To use it, a person reviews the draft, puts it in a namespace draft (config draft patch) and opens a proposal (config proposals create), which a person approves like any other change.",
			Examples: []string{
				`otomo ai localization draft --kind announcement --languages ja,fr --entries '{"title":"Winter event","body":"Starts Friday"}'`,
			},
			MinRole: "viewer", Write: true,
			Params: []Param{
				{Name: "kind", Type: "string", Required: true, Enum: []string{"announcement", "strings"}, Desc: "announcement (parts of one message to players) or strings (separate string-table entries)"},
				{Name: "languages", Type: "array", Items: "string", Required: true, Desc: "Target languages as BCP 47 codes, e.g. ja, fr, pt-BR"},
				{Name: "entries", Type: "object", Required: true, Desc: "The texts to translate, as {\"key\": \"text\"}"},
				{Name: "source_language", Type: "string", Desc: "The texts' language (default: the glossary's source_language, else en)"},
			},
			Output: objSchema(map[string]any{
				"draft":  anyObject,
				"usage":  anyObject,
				"review": map[string]any{"type": "string"},
				"next":   map[string]any{"type": "string"},
			}),
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				entries, ok := in["entries"].(map[string]any)
				if !ok || len(entries) == 0 {
					return nil, Fail("usage", "entries is an object of key to text, with at least one entry")
				}
				keys := make([]string, 0, len(entries))
				for k := range entries {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				list := make([]map[string]any, 0, len(keys))
				for _, k := range keys {
					text, isStr := entries[k].(string)
					if !isStr {
						return nil, Fail("usage", "entries.%s is not text", k)
					}
					list = append(list, map[string]any{"key": k, "text": text})
				}
				var glossary glossaryDoc
				var d draftDoc
				if err := x.Get(ctx, nsPath(GlossaryNamespace, "/draft"), nil, &d); err == nil {
					if m, isObj := d.Document.(map[string]any); isObj {
						glossary.SourceLanguage, _ = m["source_language"].(string)
						glossary.Terms, _ = m["terms"].([]any)
					}
				}
				source := in.String("source_language")
				if source == "" {
					source = glossary.SourceLanguage
				}
				if source == "" {
					source = "en"
				}
				body := map[string]any{
					"kind": in.String("kind"), "source_language": source,
					"languages": stringList(in["languages"]), "entries": list,
				}
				if len(glossary.Terms) > 0 {
					body["glossary"] = glossary.Terms
				}
				var out map[string]any
				sent, err := x.Send(ctx, Request{Method: http.MethodPost, Path: aiBase + "/localization/drafts", Body: body}, &out)
				if err != nil || !sent {
					return out, err
				}
				out["next"] = "Show the draft to a person. Nothing is published: to use it, put the reviewed text in the target namespace's draft (config_draft_patch) and open a proposal (config_proposals_create) for a person to approve."
				return out, nil
			},
		},
	}
}
