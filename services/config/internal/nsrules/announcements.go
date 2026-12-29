package nsrules

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// Announcements checks the `announcements` namespace (adminui preset
// src/config/presets/announcements.ts): a row's ends_at must be after its starts_at, and
// an (id, locale) pair may appear only once. Locales compare case-insensitively because
// BCP-47 tags do, so pt-BR and pt-br are the same language.
//
// Rows whose fields are missing, null or not strings are skipped, as are timestamps that
// do not parse as RFC 3339; the schema reports those.
func Announcements(doc []byte) []schema.Issue {
	var root struct {
		Announcements []json.RawMessage `json:"announcements"`
	}
	if json.Unmarshal(doc, &root) != nil {
		return nil
	}

	type row struct {
		ID       *string `json:"id"`
		Locale   *string `json:"locale"`
		StartsAt *string `json:"starts_at"`
		EndsAt   *string `json:"ends_at"`
	}

	var issues []schema.Issue
	seen := map[[2]string]int{}
	for i, raw := range root.Announcements {
		var r row
		if json.Unmarshal(raw, &r) != nil {
			continue
		}
		base := fmt.Sprintf("/announcements/%d", i)

		if r.ID != nil && r.Locale != nil {
			key := [2]string{*r.ID, strings.ToLower(*r.Locale)}
			if first, dup := seen[key]; dup {
				issues = append(issues, schema.Issue{
					Pointer: base + "/locale",
					Message: fmt.Sprintf("announcement %q already has a %q row at /announcements/%d", *r.ID, *r.Locale, first),
				})
			} else {
				seen[key] = i
			}
		}

		if r.StartsAt != nil && r.EndsAt != nil {
			start, errS := time.Parse(time.RFC3339, *r.StartsAt)
			end, errE := time.Parse(time.RFC3339, *r.EndsAt)
			if errS == nil && errE == nil && !end.After(start) {
				issues = append(issues, schema.Issue{
					Pointer: base + "/ends_at",
					Message: "ends_at must be after starts_at",
				})
			}
		}
	}
	return issues
}
