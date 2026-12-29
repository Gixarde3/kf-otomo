package otomo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Announcements are rows in the `announcements` config namespace (docs/reference/
// namespace-presets.md). These helpers edit its draft with the same rules Config
// enforces, so a mistake is caught before the request, and leave shipping to the
// normal version + release flow.

const announcementsNS = "announcements"

var (
	annID     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	annLocale = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{1,8})*$`)
)

func validateAnnouncement(row map[string]any) error {
	id, _ := row["id"].(string)
	loc, _ := row["locale"].(string)
	title, _ := row["title"].(string)
	body, _ := row["body"].(string)
	switch {
	case !annID.MatchString(id):
		return fmt.Errorf("id %q must be lower-case letters, digits and dashes (max 48)", id)
	case !annLocale.MatchString(loc):
		return fmt.Errorf("locale %q must be a BCP-47 tag such as en, ja, pt-BR", loc)
	case utf8.RuneCountInString(title) < 1 || utf8.RuneCountInString(title) > 120:
		return fmt.Errorf("title must be 1-120 characters")
	case utf8.RuneCountInString(body) < 1 || utf8.RuneCountInString(body) > 2000:
		return fmt.Errorf("body must be 1-2000 characters")
	}
	if o, ok := row["order"].(int64); ok && (o < 0 || o > 9999) {
		return fmt.Errorf("order must be 0-9999")
	}
	var start, end time.Time
	for _, k := range []string{"starts_at", "ends_at"} {
		v, _ := row[k].(string)
		if v == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return fmt.Errorf("%s must be RFC 3339 like 2026-11-08T10:00:00Z", k)
		}
		if k == "starts_at" {
			start = t
		} else {
			end = t
		}
	}
	if !start.IsZero() && !end.IsZero() && !end.After(start) {
		return fmt.Errorf("ends_at must be after starts_at")
	}
	return nil
}

type annDraft struct {
	revision int64
	rows     []map[string]any
	raw      []any
}

func loadAnnouncements(ctx context.Context, x *Exec) (annDraft, error) {
	d, err := getDraft(ctx, x, announcementsNS)
	if err != nil {
		if e := AsError(err); e.ExitCode == ExitNotFound {
			return annDraft{}, Fail("not_found", "this environment has no announcements namespace").
				WithHint("An admin creates it from the preset in docs/reference/namespace-presets.md.")
		}
		return annDraft{}, err
	}
	doc, _ := d.Document.(map[string]any)
	raw, _ := doc["announcements"].([]any)
	out := annDraft{revision: d.Revision, raw: raw}
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			out.rows = append(out.rows, m)
		}
	}
	return out, nil
}

// saveAnnouncements replaces the whole array, which is how Config expresses adding or
// removing rows; `was` carries the array as read so a concurrent edit is a conflict.
func saveAnnouncements(ctx context.Context, x *Exec, d annDraft, rows []map[string]any) (any, error) {
	for _, r := range rows {
		if err := validateAnnouncement(r); err != nil {
			return nil, Fail("usage", "%v", err)
		}
	}
	seen := map[string]bool{}
	for _, r := range rows {
		k := fmt.Sprint(r["id"], "/", r["locale"])
		if seen[k] {
			return nil, Fail("conflict", "two rows share id and locale %s", k)
		}
		seen[k] = true
	}
	value := make([]any, 0, len(rows))
	for _, r := range rows {
		value = append(value, r)
	}
	was := d.raw
	if was == nil {
		was = []any{}
	}
	change := map[string]any{"op": "set", "path": []any{"announcements"}, "was": was, "value": value}
	body := map[string]any{"base_revision": d.revision, "changes": []any{change}}
	var out any
	sent, err := x.Send(ctx, Request{Method: http.MethodPatch, Path: nsPath(announcementsNS, "/draft"), Body: body}, &out)
	if err != nil {
		return nil, err
	}
	res := map[string]any{"announcements": rows,
		"next": "The draft is saved; players see it only after `otomo config versions create announcements` and `otomo config releases publish --channel <ch>`."}
	if sent {
		res["draft"] = out
	}
	return res, nil
}

func normaliseInts(m map[string]any) {
	for k, v := range m {
		if f, ok := v.(float64); ok && f == float64(int64(f)) {
			m[k] = int64(f)
		}
		if n, ok := v.(json.Number); ok {
			if i, err := n.Int64(); err == nil {
				m[k] = i
			}
		}
	}
}

func announcementCommands() []*Command {
	pID := Param{Name: "id", Type: "string", Required: true, Positional: 1, Desc: "Announcement id (groups its translations)"}
	return []*Command{
		{
			Name: "announcements.list", Summary: "List announcements in the draft",
			Help:     "Shows the rows of the announcements namespace's draft (one row per language), sorted by order. What players see is the released version.",
			Examples: []string{"otomo announcements list --env staging"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{{Name: "locale", Type: "string", Desc: "Only this language"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				d, err := loadAnnouncements(ctx, x)
				if err != nil {
					return nil, err
				}
				rows := []map[string]any{}
				for _, r := range d.rows {
					if l := in.String("locale"); l == "" || r["locale"] == l {
						rows = append(rows, r)
					}
				}
				sort.SliceStable(rows, func(i, j int) bool { return fmt.Sprint(rows[i]["order"]) < fmt.Sprint(rows[j]["order"]) })
				return map[string]any{"revision": d.revision, "announcements": rows}, nil
			},
		},
		{
			Name: "announcements.add", Summary: "Add an announcement (one language) to the draft",
			Help:     "Adds a row with the same checks Config applies (id and locale format, lengths, ends after starts, no duplicate id + locale). Unpublished unless --published. Ship it with a version and a release.",
			Examples: []string{`otomo announcements add spring-event --locale en --title "Spring event" --body "From Friday" --published --starts-at 2026-11-10T00:00:00Z --env staging`},
			MinRole:  "live_ops", Write: true,
			Params: []Param{pID,
				{Name: "locale", Type: "string", Default: "en", Desc: "Language tag"},
				{Name: "title", Type: "string", Required: true, Desc: "Title, 1-120 characters"},
				{Name: "body", Type: "string", Required: true, Desc: "Text, 1-2000 characters"},
				{Name: "published", Type: "boolean", Default: false, Desc: "Whether players may be shown it"},
				{Name: "starts_at", Type: "string", Format: "date-time", Desc: "RFC 3339 start (optional)"},
				{Name: "ends_at", Type: "string", Format: "date-time", Desc: "RFC 3339 end (optional)"},
				{Name: "order", Type: "integer", Default: int64(100), Desc: "Lower sorts first (0-9999)"},
				{Name: "replace", Type: "boolean", Desc: "Replace an existing row with the same id and locale"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				d, err := loadAnnouncements(ctx, x)
				if err != nil {
					return nil, err
				}
				row := map[string]any{"id": in.String("id"), "locale": in.String("locale"), "title": in.String("title"),
					"body": in.String("body"), "published": in.Bool("published", false), "order": in.Int("order", 100),
					"starts_at": nil, "ends_at": nil}
				for _, k := range []string{"starts_at", "ends_at"} {
					if v := in.String(k); v != "" {
						row[k] = v
					}
				}
				var rows []map[string]any
				replaced := false
				for _, r := range d.rows {
					normaliseInts(r)
					if r["id"] == row["id"] && r["locale"] == row["locale"] {
						if !in.Bool("replace", false) {
							return nil, Fail("conflict", "announcement %s (%s) already exists", row["id"], row["locale"]).
								WithHint("Pass --replace to overwrite it, or use `otomo announcements schedule`.")
						}
						rows = append(rows, row)
						replaced = true
						continue
					}
					rows = append(rows, r)
				}
				if !replaced {
					rows = append(rows, row)
				}
				return saveAnnouncements(ctx, x, d, rows)
			},
		},
		{
			Name: "announcements.schedule", Summary: "Change when an announcement shows, or publish/unpublish it",
			Help:     "Sets starts_at, ends_at and/or published on every language of an announcement (or one, with --locale). 'none' clears a time.",
			Examples: []string{"otomo announcements schedule spring-event --starts-at 2026-11-10T00:00:00Z --ends-at 2026-11-17T00:00:00Z --published --env staging"},
			MinRole:  "live_ops", Write: true, Idempotent: true,
			Params: []Param{pID, {Name: "locale", Type: "string", Desc: "Only this language"},
				{Name: "starts_at", Type: "string", Desc: "RFC 3339, or none"},
				{Name: "ends_at", Type: "string", Desc: "RFC 3339, or none"},
				{Name: "published", Type: "boolean", Desc: "Publish or unpublish"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				d, err := loadAnnouncements(ctx, x)
				if err != nil {
					return nil, err
				}
				hit := 0
				for _, r := range d.rows {
					normaliseInts(r)
					if r["id"] != in.String("id") || (in.String("locale") != "" && r["locale"] != in.String("locale")) {
						continue
					}
					hit++
					for _, k := range []string{"starts_at", "ends_at"} {
						if in.Has(k) {
							if v := in.String(k); v == "" || v == "none" {
								r[k] = nil
							} else {
								r[k] = v
							}
						}
					}
					if in.Has("published") {
						r["published"] = in.Bool("published", false)
					}
				}
				if hit == 0 {
					return nil, Fail("not_found", "no announcement %q%s", in.String("id"), localeNote(in.String("locale")))
				}
				return saveAnnouncements(ctx, x, d, d.rows)
			},
		},
		{
			Name: "announcements.remove", Summary: "Remove an announcement from the draft",
			Help:     "Removes every language of an announcement, or one with --locale. Players keep seeing it until a release without it is published.",
			Examples: []string{"otomo announcements remove spring-event --env staging"},
			MinRole:  "live_ops", Write: true,
			Params: []Param{pID, {Name: "locale", Type: "string", Desc: "Only this language"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				d, err := loadAnnouncements(ctx, x)
				if err != nil {
					return nil, err
				}
				var keep []map[string]any
				for _, r := range d.rows {
					normaliseInts(r)
					if r["id"] == in.String("id") && (in.String("locale") == "" || r["locale"] == in.String("locale")) {
						continue
					}
					keep = append(keep, r)
				}
				if len(keep) == len(d.rows) {
					return nil, Fail("not_found", "no announcement %q%s", in.String("id"), localeNote(in.String("locale")))
				}
				return saveAnnouncements(ctx, x, d, keep)
			},
		},
	}
}

func localeNote(l string) string {
	if strings.TrimSpace(l) == "" {
		return ""
	}
	return " in locale " + l
}
