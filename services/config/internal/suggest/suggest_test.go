package suggest

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/config/internal/diff"
)

func ops(spec string) []diff.Change {
	// spec is a list like "add:/a remove:/b replace:/c"; values are deliberately
	// set to a secret-looking literal so a leak would be visible in the output.
	var out []diff.Change
	for _, f := range strings.Fields(spec) {
		op, path, _ := strings.Cut(f, ":")
		out = append(out, diff.Change{Op: op, Path: path, From: "LEAK-from", To: "LEAK-to"})
	}
	return out
}

func repeat(op, prefix string, n int) []diff.Change {
	out := make([]diff.Change, n)
	for i := range out {
		out[i] = diff.Change{Op: op, Path: fmt.Sprintf("/%s/%d", prefix, i), To: "LEAK"}
	}
	return out
}

func TestSuggestTable(t *testing.T) {
	head := Input{Channel: "live", HeadReleaseID: 7, HeadMinClientVersion: "1.4.0"}
	cases := []struct {
		name      string
		in        func() Input
		title     string
		warnHas   []string
		warnNone  []string
		version   string
		nChanges  int
		bodyHas   []string
		notInBody []string
	}{
		{
			name:     "empty diff republishes and warns",
			in:       func() Input { return head },
			title:    "Republish current settings",
			warnHas:  []string{"Nothing would change"},
			version:  "1.4.0",
			nChanges: 0,
		},
		{
			name: "unchanged namespace is not a change",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{{Namespace: "loot", FromVersion: 2, ToVersion: 2}}
				return i
			},
			title:    "Republish current settings",
			warnHas:  []string{"Nothing would change"},
			version:  "1.4.0",
			nChanges: 0,
		},
		{
			name: "only additions",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{{Namespace: "announcements", FromVersion: 3, ToVersion: 4, Ops: ops("add:/entries/2 add:/entries/3")}}
				return i
			},
			title:     "Add announcements (+2)",
			warnNone:  []string{"Removes"},
			version:   "1.4.0",
			nChanges:  1,
			bodyHas:   []string{"- announcements: +2 [entries[2], entries[3]]"},
			notInBody: []string{"LEAK"},
		},
		{
			name: "only removals warn",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{{Namespace: "loot", FromVersion: 1, ToVersion: 2, Ops: ops("remove:/a remove:/b remove:/c")}}
				return i
			},
			title:    "Remove loot (-3)",
			warnHas:  []string{"Removes 3 settings"},
			version:  "1.4.0",
			nChanges: 1,
		},
		{
			name: "singular removal",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{{Namespace: "loot", FromVersion: 1, ToVersion: 2, Ops: ops("remove:/a")}}
				return i
			},
			title:   "Remove loot (-1)",
			warnHas: []string{"Removes 1 setting that"},
			version: "1.4.0", nChanges: 1,
		},
		{
			name: "mixed namespaces ordered by size",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{
					{Namespace: "announcements", FromVersion: 3, ToVersion: 4, Ops: ops("add:/e/1 add:/e/2")},
					{Namespace: "session.rules", FromVersion: 1, ToVersion: 2, Ops: ops("replace:/a replace:/b replace:/c")},
				}
				return i
			},
			title:    "Update session.rules (3 changed), announcements (+2)",
			version:  "1.4.0",
			nChanges: 2,
		},
		{
			name: "new and removed namespaces",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{
					{Namespace: "events", Audience: "client", FromVersion: 0, ToVersion: 1},
					{Namespace: "old", Audience: "client", FromVersion: 5, ToVersion: 0},
				}
				return i
			},
			title:    "Update events (new), old (removed)",
			warnHas:  []string{"old will no longer be sent"},
			version:  "1.4.0",
			nChanges: 2,
			bodyHas:  []string{"- events: now included (version 1)", "- old: no longer included"},
		},
		{
			name: "new version with identical documents",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{{Namespace: "loot", FromVersion: 1, ToVersion: 2}}
				return i
			},
			title:    "Update loot (new version)",
			version:  "1.4.0",
			nChanges: 1,
		},
		{
			name: "many namespaces truncate with a count",
			in: func() Input {
				i := head
				for n := 0; n < 30; n++ {
					i.Namespaces = append(i.Namespaces, NamespaceChange{
						Namespace: fmt.Sprintf("namespace_%02d", n), FromVersion: 1, ToVersion: 2, Ops: ops("replace:/x"),
					})
				}
				return i
			},
			title:    "", // checked by shape below
			version:  "1.4.0",
			nChanges: 30,
		},
		{
			name: "unicode namespace and path",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{{Namespace: "ショップ", FromVersion: 1, ToVersion: 2, Ops: ops("replace:/価格/日本")}}
				return i
			},
			title:    "Update ショップ (1 changed)",
			version:  "1.4.0",
			nChanges: 1,
			bodyHas:  []string{"[価格.日本]"},
		},
		{
			name: "very long key is bounded",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{{Namespace: strings.Repeat("n", 80), FromVersion: 1, ToVersion: 2, Ops: ops("replace:/" + strings.Repeat("k", 200))}}
				return i
			},
			title:    "", // shape only
			version:  "1.4.0",
			nChanges: 1,
		},
		{
			name: "secret-like paths never carry values and cut at the key",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{{Namespace: "auth", FromVersion: 1, ToVersion: 2,
					Ops: ops("replace:/provider/apiToken/value remove:/password add:/db/client_secret/x")}}
				return i
			},
			title:     "Update auth (+1, -1, 1 changed)",
			version:   "1.4.0",
			nChanges:  1,
			bodyHas:   []string{"provider.apiToken", "password", "db.client_secret"},
			notInBody: []string{"LEAK", "value", "/x"},
		},
		{
			name: "markup and newlines in names are flattened",
			in: func() Input {
				i := head
				i.Namespaces = []NamespaceChange{{Namespace: "a\nb<script>`x`", FromVersion: 1, ToVersion: 2, Ops: ops("replace:/p")}}
				return i
			},
			title:    "Update a b script x (1 changed)",
			version:  "1.4.0",
			nChanges: 1,
		},
		{
			name: "packs added and removed",
			in: func() Input {
				i := head
				i.PacksAdded = []string{"spring.pack"}
				i.PacksRemoved = []string{"winter.pack"}
				return i
			},
			title:    "Update 2 packs",
			warnHas:  []string{"Removes 1 content pack"},
			version:  "1.4.0",
			nChanges: 0,
			bodyHas:  []string{"packs added: spring.pack", "packs removed: winter.pack"},
		},
		{
			name: "every pack removed is said plainly",
			in: func() Input {
				i := head
				i.PacksRemoved = []string{"levels.pck", "music.pck"}
				i.AllPacksRemoved = true
				return i
			},
			title:    "Remove 2 packs",
			warnHas:  []string{"Removes all 2 content packs: game clients delete the content they have installed"},
			version:  "1.4.0",
			nChanges: 0,
			bodyHas:  []string{"all 2 content packs removed: levels.pck, music.pck"},
		},
		{
			name: "only a pack added",
			in: func() Input {
				i := head
				i.PacksAdded = []string{"spring.pack"}
				return i
			},
			title:    "Add 1 pack",
			version:  "1.4.0",
			nChanges: 0,
		},
		{
			name: "lowered client gate warns",
			in: func() Input {
				i := head
				i.MinClientVersion = "1.2.0"
				return i
			},
			title:    "Change the oldest allowed game version to 1.2.0",
			warnHas:  []string{"Lowers the oldest allowed game version from 1.4.0 to 1.2.0"},
			warnNone: []string{"Nothing would change"},
			version:  "1.2.0",
		},
		{
			name: "raised client gate warns",
			in: func() Input {
				i := head
				i.MinClientVersion = "2.0.0"
				return i
			},
			title:   "Change the oldest allowed game version to 2.0.0",
			warnHas: []string{"Raises the oldest allowed game version to 2.0.0"},
			version: "2.0.0",
		},
		{
			name: "invalid client version falls back to the head",
			in: func() Input {
				i := head
				i.MinClientVersion = "banana"
				return i
			},
			title:   "Republish current settings",
			version: "1.4.0",
		},
		{
			name:    "never-published channel",
			in:      func() Input { return Input{Channel: "dev"} },
			title:   "Initial release",
			warnHas: []string{"no release yet"},
			version: "1.0.0",
		},
		{
			name: "never-published channel with content",
			in: func() Input {
				return Input{Channel: "dev", Namespaces: []NamespaceChange{{Namespace: "loot", FromVersion: 0, ToVersion: 1}}}
			},
			title:    "Add loot (new)",
			warnNone: []string{"no release yet"},
			version:  "1.0.0", nChanges: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Suggest(tc.in())
			if tc.title != "" && got.SuggestedTitle != tc.title {
				t.Errorf("title = %q, want %q", got.SuggestedTitle, tc.title)
			}
			if n := utf8.RuneCountInString(got.SuggestedTitle); n > MaxTitleRunes || n == 0 {
				t.Errorf("title length %d out of bounds: %q", n, got.SuggestedTitle)
			}
			if n := utf8.RuneCountInString(got.SuggestedMessage); n > MaxMessageRunes {
				t.Errorf("message length %d exceeds %d", n, MaxMessageRunes)
			}
			if !utf8.ValidString(got.SuggestedMessage) {
				t.Errorf("message is not valid UTF-8")
			}
			if got.NextVersion != tc.version {
				t.Errorf("next_version = %q, want %q", got.NextVersion, tc.version)
			}
			if len(got.Changes) != tc.nChanges {
				t.Errorf("changes = %d, want %d", len(got.Changes), tc.nChanges)
			}
			all := strings.Join(got.Warnings, "\n")
			for _, w := range tc.warnHas {
				if !strings.Contains(all, w) {
					t.Errorf("warnings %q lack %q", all, w)
				}
			}
			for _, w := range tc.warnNone {
				if strings.Contains(all, w) {
					t.Errorf("warnings %q unexpectedly contain %q", all, w)
				}
			}
			for _, w := range tc.bodyHas {
				if !strings.Contains(got.SuggestedBody, w) {
					t.Errorf("body %q lacks %q", got.SuggestedBody, w)
				}
			}
			for _, w := range tc.notInBody {
				if strings.Contains(got.SuggestedMessage, w) {
					t.Errorf("message %q leaks %q", got.SuggestedMessage, w)
				}
			}
			if strings.Contains(got.SuggestedMessage, "LEAK") {
				t.Errorf("message leaks a value: %q", got.SuggestedMessage)
			}
			if got.Changes == nil || got.Warnings == nil || got.PacksAdded == nil || got.PacksRemoved == nil {
				t.Errorf("slices must be non-nil so JSON renders [] not null")
			}
		})
	}
}

func TestManyNamespacesTitleShape(t *testing.T) {
	in := Input{HeadReleaseID: 1, HeadMinClientVersion: "1.0.0"}
	for n := 0; n < 30; n++ {
		in.Namespaces = append(in.Namespaces, NamespaceChange{
			Namespace: fmt.Sprintf("namespace_%02d", n), FromVersion: 1, ToVersion: 2, Ops: repeat("replace", "k", 1),
		})
	}
	got := Suggest(in)
	if !strings.HasPrefix(got.SuggestedTitle, "Update namespace_00 (1 changed)") ||
		!strings.Contains(got.SuggestedTitle, " and ") || !strings.HasSuffix(got.SuggestedTitle, " more") {
		t.Errorf("title = %q", got.SuggestedTitle)
	}
	if n := utf8.RuneCountInString(got.SuggestedMessage); n > MaxMessageRunes {
		t.Errorf("message too long: %d", n)
	}
	if len(got.Changes) != 30 {
		t.Errorf("structured changes must stay complete, got %d", len(got.Changes))
	}
}

func TestLongKeysAreBounded(t *testing.T) {
	long := strings.Repeat("k", 200)
	got := Suggest(Input{HeadReleaseID: 1, HeadMinClientVersion: "1.0.0", Namespaces: []NamespaceChange{
		{Namespace: strings.Repeat("n", 80), FromVersion: 1, ToVersion: 2, Ops: ops("replace:/" + long)},
	}})
	if strings.Contains(got.SuggestedMessage, strings.Repeat("k", 60)) || strings.Contains(got.SuggestedMessage, strings.Repeat("n", 40)) {
		t.Errorf("long names must be truncated: %q", got.SuggestedMessage)
	}
	if !strings.Contains(got.SuggestedMessage, "…") {
		t.Errorf("truncation must be visible: %q", got.SuggestedMessage)
	}
}

func TestMessageNeverExceedsPublishLimitWithManyPaths(t *testing.T) {
	in := Input{HeadReleaseID: 1, HeadMinClientVersion: "1.0.0"}
	for n := 0; n < 60; n++ {
		in.Namespaces = append(in.Namespaces, NamespaceChange{
			Namespace: fmt.Sprintf("ns%d", n), FromVersion: 1, ToVersion: 2,
			Ops: ops("replace:/" + strings.Repeat("é", 40) + " add:/b/c/d"),
		})
	}
	got := Suggest(in)
	if n := utf8.RuneCountInString(got.SuggestedMessage); n > MaxMessageRunes {
		t.Errorf("message = %d runes", n)
	}
	if !utf8.ValidString(got.SuggestedMessage) {
		t.Errorf("truncation split a rune")
	}
}

func TestDeterministic(t *testing.T) {
	in := Input{HeadReleaseID: 1, HeadMinClientVersion: "1.0.0", Namespaces: []NamespaceChange{
		{Namespace: "b", FromVersion: 1, ToVersion: 2, Ops: ops("add:/x")},
		{Namespace: "a", FromVersion: 1, ToVersion: 2, Ops: ops("add:/x")},
	}}
	if got := Suggest(in).SuggestedTitle; got != "Add a (+1), b (+1)" {
		t.Errorf("tie must break by name, got %q", got)
	}
}

func TestCompareVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{{"1.0.0", "1.0.0", 0}, {"1.2.0", "1.10.0", -1}, {"2.0.0", "1.99.99", 1}, {"x", "1.0.0", 0}} {
		if got := compareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("compare(%q,%q)=%d want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
