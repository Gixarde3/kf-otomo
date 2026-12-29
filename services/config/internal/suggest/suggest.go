// Package suggest turns the difference between a release a staff member is about to
// publish and the channel's current head into the words and numbers the publish form
// would otherwise make them type: the message and the minimum client version.
//
// Everything here is a pure function of Input. The API layer reads the database and
// fills Input; nothing in this package does I/O, so each rule is pinned by a literal
// table in the tests.
//
// Values never appear in the output. A message is built from namespace names, key
// paths and counts only, so a field named like a secret cannot leak through a release
// message, which is stored, shown in history and sent to reviewers.
package suggest

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/config/internal/diff"
)

const (
	// MaxTitleRunes is the longest suggested title; it is the length git tooling
	// treats as a comfortable first line.
	MaxTitleRunes = 72
	// MaxMessageRunes is the publish endpoint's message limit; a suggestion never
	// exceeds it so it can always be sent unedited.
	MaxMessageRunes = 500
	// maxPathsPerNamespace caps the notable paths listed under one namespace.
	maxPathsPerNamespace = 3
	// maxPathRunes bounds a path shown to a human.
	maxPathRunes = 48
	// maxNameRunes bounds a namespace name inside the title.
	maxNameRunes = 28
	// maxBodyRunes bounds the optional body below the title.
	maxBodyRunes = 380
	// DefaultMinClientVersion is suggested for a channel with no release to copy from.
	DefaultMinClientVersion = "1.0.0"
)

// NamespaceChange describes one namespace's move from the head to the draft set.
//
// FromVersion is 0 when the head does not include the namespace; ToVersion is 0 when
// the draft set does not include it. Ops are the key-level differences between the two
// versions' documents and are only meaningful when both versions are non-zero.
type NamespaceChange struct {
	Namespace   string
	Audience    string
	FromVersion int
	ToVersion   int
	Ops         []diff.Change
}

// Input is everything the suggestion depends on.
type Input struct {
	Channel string
	// HeadReleaseID is 0 for a channel that has never been published to.
	HeadReleaseID int64
	// HeadMinClientVersion is the head's minimum client version, "" if none.
	HeadMinClientVersion string
	// MinClientVersion is the value the form would send; "" means "unchanged".
	MinClientVersion string
	Namespaces       []NamespaceChange
	PacksAdded       []string
	PacksRemoved     []string
	// AllPacksRemoved is set when the head carries packs and the selection keeps none:
	// game clients then delete all of their installed content, so it is said plainly.
	AllPacksRemoved bool
}

// Change is the structured, per-namespace summary returned to the UI.
type Change struct {
	Namespace   string   `json:"namespace"`
	Audience    string   `json:"audience"`
	Status      string   `json:"status"` // added, removed, changed
	FromVersion int      `json:"from_version"`
	ToVersion   int      `json:"to_version"`
	Added       int      `json:"added"`
	Removed     int      `json:"removed"`
	Changed     int      `json:"changed"`
	Paths       []string `json:"paths"`
}

// Result is the suggestion.
type Result struct {
	NextVersion      string   `json:"next_version"`
	SuggestedTitle   string   `json:"suggested_title"`
	SuggestedBody    string   `json:"suggested_body"`
	SuggestedMessage string   `json:"suggested_message"`
	Changes          []Change `json:"changes"`
	PacksAdded       []string `json:"packs_added"`
	PacksRemoved     []string `json:"packs_removed"`
	Warnings         []string `json:"warnings"`
}

// Suggest computes the suggestion. It never fails: a pathological input degrades to a
// generic title rather than an error, because the form must always be fillable.
//
// Version rule: the suggested minimum client version is the caller's own value when
// it is a valid x.y.z, else the one the channel already has, else 1.0.0 for an empty
// channel. It is deliberately never bumped automatically, because raising it asks
// every player below it to update; that is a decision for the update gate, not a side
// effect of publishing config.
func Suggest(in Input) Result {
	res := Result{
		Changes:      []Change{},
		PacksAdded:   cleanNames(in.PacksAdded),
		PacksRemoved: cleanNames(in.PacksRemoved),
		Warnings:     []string{},
	}
	res.NextVersion = nextVersion(in)

	removedKeys := 0
	for _, n := range in.Namespaces {
		c, ok := summarise(n)
		if !ok {
			continue
		}
		removedKeys += c.Removed
		if c.Status == "removed" {
			res.Warnings = append(res.Warnings,
				fmt.Sprintf("%s will no longer be sent to players or servers.", clean(n.Namespace, maxNameRunes)))
		}
		res.Changes = append(res.Changes, c)
	}
	sort.SliceStable(res.Changes, func(i, j int) bool {
		a, b := res.Changes[i], res.Changes[j]
		if wa, wb := weight(a), weight(b); wa != wb {
			return wa > wb
		}
		return a.Namespace < b.Namespace
	})

	versionMoved := in.HeadReleaseID != 0 && res.NextVersion != in.HeadMinClientVersion
	nothing := len(res.Changes) == 0 && len(res.PacksAdded) == 0 && len(res.PacksRemoved) == 0 && !versionMoved
	switch {
	case in.HeadReleaseID == 0 && len(res.Changes) == 0:
		res.Warnings = append(res.Warnings, "This channel has no release yet; nothing is selected to publish.")
	case nothing:
		res.Warnings = append(res.Warnings, "Nothing would change compared with what is live now.")
	}
	if removedKeys > 0 {
		res.Warnings = append(res.Warnings,
			fmt.Sprintf("Removes %d %s that players or servers may still rely on.", removedKeys, plural(removedKeys, "setting", "settings")))
	}
	switch n := len(res.PacksRemoved); {
	case in.AllPacksRemoved && n > 0:
		res.Warnings = append(res.Warnings,
			fmt.Sprintf("Removes all %d content %s: game clients delete the content they have installed, and nothing replaces it.", n, plural(n, "pack", "packs")))
	case n > 0:
		res.Warnings = append(res.Warnings,
			fmt.Sprintf("Removes %d content %s.", n, plural(n, "pack", "packs")))
	}
	if in.HeadMinClientVersion != "" {
		switch cmp := compareVersions(res.NextVersion, in.HeadMinClientVersion); {
		case cmp < 0:
			res.Warnings = append(res.Warnings,
				fmt.Sprintf("Lowers the oldest allowed game version from %s to %s; players on older builds can connect again.", in.HeadMinClientVersion, res.NextVersion))
		case cmp > 0:
			res.Warnings = append(res.Warnings,
				fmt.Sprintf("Raises the oldest allowed game version to %s; players on older builds will be asked to update.", res.NextVersion))
		}
	}

	res.SuggestedTitle = title(in, res, versionMoved)
	res.SuggestedBody = body(res, in.AllPacksRemoved)
	res.SuggestedMessage = res.SuggestedTitle
	if res.SuggestedBody != "" {
		res.SuggestedMessage += "\n\n" + res.SuggestedBody
	}
	res.SuggestedMessage = truncateRunes(res.SuggestedMessage, MaxMessageRunes)
	return res
}

func nextVersion(in Input) string {
	if v := strings.TrimSpace(in.MinClientVersion); validVersion(v) {
		return v
	}
	if validVersion(in.HeadMinClientVersion) {
		return in.HeadMinClientVersion
	}
	return DefaultMinClientVersion
}

// summarise counts one namespace's leaf changes. ok is false when it did not change.
func summarise(n NamespaceChange) (Change, bool) {
	c := Change{
		Namespace: n.Namespace, Audience: n.Audience,
		FromVersion: n.FromVersion, ToVersion: n.ToVersion, Paths: []string{},
	}
	switch {
	case n.FromVersion == 0 && n.ToVersion == 0:
		return c, false
	case n.FromVersion == 0:
		c.Status = "added"
		return c, true
	case n.ToVersion == 0:
		c.Status = "removed"
		return c, true
	case n.FromVersion == n.ToVersion:
		return c, false
	}
	c.Status = "changed"
	seen := map[string]bool{}
	for _, op := range n.Ops {
		switch op.Op {
		case "add":
			c.Added++
		case "remove":
			c.Removed++
		default:
			c.Changed++
		}
		p := displayPath(op.Path)
		if p != "" && !seen[p] && len(c.Paths) < maxPathsPerNamespace {
			seen[p] = true
			c.Paths = append(c.Paths, p)
		}
	}
	return c, true
}

func weight(c Change) int {
	if c.Status != "changed" {
		return 1 << 20
	}
	return c.Added + c.Removed + c.Changed
}

func title(in Input, res Result, versionMoved bool) string {
	if len(res.Changes) == 0 && len(res.PacksAdded) == 0 && len(res.PacksRemoved) == 0 {
		switch {
		case versionMoved:
			return "Change the oldest allowed game version to " + res.NextVersion
		case in.HeadReleaseID == 0:
			return "Initial release"
		}
		return "Republish current settings"
	}
	pieces := make([]string, 0, len(res.Changes)+1)
	for _, c := range res.Changes {
		name := clean(c.Namespace, maxNameRunes)
		switch c.Status {
		case "added":
			pieces = append(pieces, name+" (new)")
		case "removed":
			pieces = append(pieces, name+" (removed)")
		default:
			pieces = append(pieces, name+" ("+counts(c)+")")
		}
	}
	if n := len(res.PacksAdded) + len(res.PacksRemoved); n > 0 {
		pieces = append(pieces, fmt.Sprintf("%d %s", n, plural(n, "pack", "packs")))
	}
	verb := "Update"
	switch {
	case onlyAdds(res):
		verb = "Add"
	case onlyRemoves(res):
		verb = "Remove"
	}
	out := verb + " "
	for i, p := range pieces {
		sep := ""
		if i > 0 {
			sep = ", "
		}
		cand := out + sep + p
		more := ""
		if rest := len(pieces) - i - 1; rest > 0 {
			more = fmt.Sprintf(", and %d more", rest)
		}
		if utf8.RuneCountInString(cand+more) > MaxTitleRunes {
			if i == 0 {
				return truncateRunes(cand, MaxTitleRunes)
			}
			return truncateRunes(out+fmt.Sprintf(", and %d more", len(pieces)-i), MaxTitleRunes)
		}
		out = cand
	}
	return out
}

// onlyAdds reports a release that adds and never removes or edits anything.
func onlyAdds(res Result) bool {
	any := len(res.PacksAdded) > 0
	for _, c := range res.Changes {
		if c.Status == "removed" || c.Removed > 0 || c.Changed > 0 {
			return false
		}
		any = any || c.Status == "added" || c.Added > 0
	}
	return any && len(res.PacksRemoved) == 0
}

// onlyRemoves reports a release that removes and never adds or edits anything.
func onlyRemoves(res Result) bool {
	any := len(res.PacksRemoved) > 0
	for _, c := range res.Changes {
		if c.Status == "added" || c.Added > 0 || c.Changed > 0 {
			return false
		}
		any = any || c.Status == "removed" || c.Removed > 0
	}
	return any && len(res.PacksAdded) == 0
}

// counts renders "+2, -1, 3 changed"; a namespace with a new version but no
// key-level difference reads "new version".
func counts(c Change) string {
	var parts []string
	if c.Added > 0 {
		parts = append(parts, "+"+strconv.Itoa(c.Added))
	}
	if c.Removed > 0 {
		parts = append(parts, "-"+strconv.Itoa(c.Removed))
	}
	if c.Changed > 0 {
		parts = append(parts, strconv.Itoa(c.Changed)+" changed")
	}
	if len(parts) == 0 {
		return "new version"
	}
	return strings.Join(parts, ", ")
}

func body(res Result, allPacksRemoved bool) string {
	var lines []string
	for _, c := range res.Changes {
		name := clean(c.Namespace, maxNameRunes)
		switch c.Status {
		case "added":
			lines = append(lines, fmt.Sprintf("- %s: now included (version %d)", name, c.ToVersion))
		case "removed":
			lines = append(lines, fmt.Sprintf("- %s: no longer included", name))
		default:
			line := fmt.Sprintf("- %s: %s", name, counts(c))
			if len(c.Paths) > 0 {
				line += " [" + strings.Join(c.Paths, ", ") + "]"
			}
			lines = append(lines, line)
		}
	}
	if len(res.PacksAdded) > 0 {
		lines = append(lines, "- packs added: "+strings.Join(res.PacksAdded, ", "))
	}
	switch {
	case allPacksRemoved && len(res.PacksRemoved) > 0:
		lines = append(lines, fmt.Sprintf("- all %d content %s removed: %s", len(res.PacksRemoved), plural(len(res.PacksRemoved), "pack", "packs"), strings.Join(res.PacksRemoved, ", ")))
	case len(res.PacksRemoved) > 0:
		lines = append(lines, "- packs removed: "+strings.Join(res.PacksRemoved, ", "))
	}
	if len(lines) == 0 {
		return ""
	}
	return truncateRunes(strings.Join(lines, "\n"), maxBodyRunes)
}

// secretWords mark a key name whose subtree must not be itemised. Values are never
// echoed at all; the words additionally cut a displayed path at the sensitive key, so
// a key that is itself a credential (a map keyed by token) is not printed below it.
var secretWords = []string{"secret", "token", "password", "passwd", "apikey", "api_key", "credential", "private"}

func secretLike(segment string) bool {
	s := strings.ToLower(segment)
	for _, w := range secretWords {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// displayPath turns RFC 6901 "/a/b/0" into "a.b[0]", safe to print on one line.
func displayPath(ptr string) string {
	if ptr == "" || ptr == "/" {
		return ""
	}
	var b strings.Builder
	for _, raw := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		seg := strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")
		if _, err := strconv.Atoi(seg); err == nil && b.Len() > 0 {
			b.WriteString("[" + seg + "]")
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(clean(seg, maxPathRunes))
		if secretLike(seg) {
			break
		}
	}
	return truncateRunes(b.String(), maxPathRunes)
}

// clean makes s safe for a one-line message: control, space and markup characters
// collapse to single spaces, and the result is bounded.
func clean(s string, limit int) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) || r == '<' || r == '>' || r == '`' {
			if !space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return truncateRunes(strings.TrimSpace(b.String()), limit)
}

// truncateRunes cuts s to at most limit runes, ending in an ellipsis when it cut.
func truncateRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return strings.TrimRight(string(r[:limit-1]), " \n,") + "…"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func cleanNames(s []string) []string {
	out := make([]string, 0, len(s))
	for _, v := range s {
		out = append(out, clean(v, maxNameRunes))
	}
	sort.Strings(out)
	return out
}

func validVersion(v string) bool {
	_, ok := parseVersion(v)
	return ok
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 9 {
			return out, false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return out, false
			}
		}
		n, _ := strconv.Atoi(p)
		out[i] = n
	}
	return out, true
}

// compareVersions orders two x.y.z strings; an unparsable one compares equal.
func compareVersions(a, b string) int {
	pa, okA := parseVersion(a)
	pb, okB := parseVersion(b)
	if !okA || !okB {
		return 0
	}
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}
