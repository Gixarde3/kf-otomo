package otomo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
)

const configBase = "/api/admin/config"

var channels = []string{"dev", "staging", "live"}

// lowerChannel is where a promotion into a channel comes from.
var lowerChannel = map[string]string{"staging": "dev", "live": "staging"}

func pNS(pos int) Param {
	return Param{Name: "namespace", Type: "string", Required: true, Positional: pos, Desc: "Config namespace name, for example announcements"}
}

func pChannel(required bool) Param {
	return Param{Name: "channel", Type: "string", Required: required, Enum: channels, Desc: "Release channel: dev, staging or live (live is what players get)"}
}

func nsPath(ns, rest string) string {
	return configBase + "/namespaces/" + url.PathEscape(ns) + rest
}

func objSchema(props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props}
}

var anyObject = map[string]any{"type": "object"}

// readDocArg reads a document from --document (JSON text or a value) or --file
// ("-" for stdin).
func readDocArg(in Args) (any, error) {
	if v, ok := in["document"]; ok {
		if s, isStr := v.(string); isStr {
			var doc any
			if err := json.Unmarshal([]byte(s), &doc); err != nil {
				return nil, Fail("usage", "document is not valid JSON: %v", err)
			}
			return doc, nil
		}
		return v, nil
	}
	if f := in.String("file"); f != "" {
		var raw []byte
		var err error
		if f == "-" {
			raw, err = readAllStdin()
		} else {
			raw, err = os.ReadFile(f)
		}
		if err != nil {
			return nil, Fail("usage", "cannot read %s: %v", f, err)
		}
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, Fail("usage", "%s is not valid JSON: %v", f, err)
		}
		return doc, nil
	}
	return nil, nil
}

type draftDoc struct {
	Namespace   string `json:"namespace"`
	Document    any    `json:"document"`
	Revision    int64  `json:"revision"`
	BaseVersion *int64 `json:"base_version"`
	UpdatedBy   string `json:"updated_by_name"`
	UpdatedAt   string `json:"updated_at"`
}

func getDraft(ctx context.Context, x *Exec, ns string) (draftDoc, error) {
	var d draftDoc
	return d, x.Get(ctx, nsPath(ns, "/draft"), nil, &d)
}

type nsSummary struct {
	Name          string `json:"name"`
	Audience      string `json:"audience"`
	Description   string `json:"description"`
	LatestVersion *int64 `json:"latest_version"`
	ArchivedAt    any    `json:"archived_at"`
	Draft         struct {
		Revision              int64 `json:"revision"`
		HasUnpublishedChanges bool  `json:"has_unpublished_changes"`
	} `json:"draft"`
}

func listNamespaces(ctx context.Context, x *Exec, archived bool) ([]nsSummary, error) {
	var q url.Values
	if archived {
		q = url.Values{"include_archived": {"1"}}
	}
	var body struct {
		Namespaces []nsSummary `json:"namespaces"`
	}
	return body.Namespaces, x.Get(ctx, configBase+"/namespaces", q, &body)
}

func configCommands() []*Command {
	return []*Command{
		{
			Name: "config.namespaces.list", Summary: "List config namespaces",
			Help:     "Shows every config namespace with its latest version and whether its draft has changes that are not in a version yet.",
			Examples: []string{"otomo config namespaces list --env staging", "otomo config namespaces list --include-archived --json"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{{Name: "include_archived", Type: "boolean", Desc: "Also list archived namespaces"}},
			Output: objSchema(map[string]any{"namespaces": map[string]any{"type": "array"}}),
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				return x.GetRaw(ctx, configBase+"/namespaces", boolQuery("include_archived", in.Bool("include_archived", false)))
			},
		},
		{
			Name: "config.namespaces.get", Summary: "Show one namespace: summary, draft and schema",
			Help:     "Shows the namespace's summary, its current draft document and revision, and its schema.",
			Examples: []string{"otomo config namespaces get announcements --env staging"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{pNS(1)},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				ns := in.String("namespace")
				all, err := listNamespaces(ctx, x, true)
				if err != nil {
					return nil, err
				}
				var sum *nsSummary
				for i := range all {
					if all[i].Name == ns {
						sum = &all[i]
					}
				}
				if sum == nil {
					return nil, Fail("not_found", "no namespace named %q", ns)
				}
				d, err := getDraft(ctx, x, ns)
				if err != nil {
					return nil, err
				}
				schema, _ := x.GetRaw(ctx, nsPath(ns, "/schema"), nil)
				return map[string]any{"namespace": sum, "draft": d, "schema": schema}, nil
			},
		},
		{
			Name: "config.namespaces.diff", Summary: "Compare two versions of a namespace, or a version and the draft",
			Help:     "Shows what changed between two refs. A ref is a version number or 'draft'. With no refs it compares the latest version with the draft, which is what the next version would contain.",
			Examples: []string{"otomo config namespaces diff announcements", "otomo config namespaces diff economy --from 3 --to 5"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{pNS(1),
				{Name: "from", Type: "string", Desc: "Older ref: a version number or draft (default: the latest version)"},
				{Name: "to", Type: "string", Desc: "Newer ref: a version number or draft (default: draft)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				ns := in.String("namespace")
				from, to := in.String("from"), in.String("to")
				if to == "" {
					to = "draft"
				}
				if from == "" {
					all, err := listNamespaces(ctx, x, true)
					if err != nil {
						return nil, err
					}
					for _, n := range all {
						if n.Name == ns && n.LatestVersion != nil {
							from = strconv.FormatInt(*n.LatestVersion, 10)
						}
					}
					if from == "" {
						return map[string]any{"from": nil, "to": to, "changes": []any{}, "note": "the namespace has no version yet; everything in the draft is new"}, nil
					}
				}
				return x.GetRaw(ctx, nsPath(ns, "/diff"), url.Values{"from": {from}, "to": {to}})
			},
		},
		{
			Name: "config.namespaces.archive", Summary: "Archive a namespace (admin)",
			Help:     "Archives a namespace so it can no longer be added to a release. There is no delete. Idempotent.",
			Examples: []string{"otomo config namespaces archive old_event --reason 'event over' --env staging --yes"},
			MinRole:  "admin", Write: true, Destructive: true, Idempotent: true,
			Params: []Param{pNS(1), {Name: "reason", Type: "string", Desc: "Why, kept in the audit log"}},
			Run:    archiveRun("archive"),
		},
		{
			Name: "config.namespaces.unarchive", Summary: "Restore an archived namespace (admin)",
			Help:     "Restores an archived namespace. Idempotent.",
			Examples: []string{"otomo config namespaces unarchive old_event --env staging"},
			MinRole:  "admin", Write: true, Idempotent: true,
			Params: []Param{pNS(1), {Name: "reason", Type: "string", Desc: "Why, kept in the audit log"}},
			Run:    archiveRun("unarchive"),
		},
		{
			Name: "config.draft.get", Summary: "Show a namespace's draft document",
			Help:     "Prints the working draft of a namespace and its revision. The revision is what a save is checked against.",
			Examples: []string{"otomo config draft get economy --json"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{pNS(1)},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				return getDraft(ctx, x, in.String("namespace"))
			},
		},
		{
			Name: "config.draft.set", Summary: "Replace a namespace's draft with a whole document",
			Help:     "Saves a complete document as the draft. It is checked against the draft revision it read, so it never overwrites a colleague's newer save. Players see nothing until a version is cut and released.",
			Examples: []string{"otomo config draft set economy --file economy.json --env staging", "otomo config draft set economy --document '{\"prices\":{}}' --dry-run"},
			MinRole:  "live_ops", Write: true, Idempotent: true,
			Params: []Param{pNS(1),
				{Name: "document", Type: "object", Desc: "The whole document (JSON). Use this or file"},
				{Name: "file", Type: "string", Desc: "Path to a JSON file holding the document, or - for stdin"},
				{Name: "revision", Type: "integer", Desc: "Draft revision the document was based on (default: the current one)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				ns := in.String("namespace")
				doc, err := readDocArg(in)
				if err != nil {
					return nil, err
				}
				if doc == nil {
					return nil, Fail("usage", "give the document with --document or --file")
				}
				rev := in.Int("revision", -1)
				if rev < 0 {
					d, err := getDraft(ctx, x, ns)
					if err != nil {
						return nil, err
					}
					rev = d.Revision
				}
				var out any
				_, err = x.Send(ctx, Request{Method: http.MethodPut, Path: nsPath(ns, "/draft"), Body: map[string]any{"document": doc, "revision": rev}}, &out)
				return out, err
			},
		},
		{
			Name: "config.draft.patch", Summary: "Change individual values in a draft",
			Help: "Applies edits at JSON Pointer paths (/prices/gold) to the draft. Each edit records the value it replaces, so a colleague's unrelated edit survives and a conflicting one is refused instead of overwritten.",
			Examples: []string{
				`otomo config draft patch economy --set '/prices/gold=120' --env staging`,
				`otomo config draft patch economy --remove /prices/old_item --dry-run`,
				`otomo config draft patch economy --changes '[{"op":"set","pointer":"/prices/gold","value":120}]' --json`},
			MinRole: "live_ops", Write: true,
			Params: []Param{pNS(1),
				{Name: "changes", Type: "array", Items: "object", Desc: "Edits: [{op: set|remove, pointer: /json/pointer, value: any}]"},
				{Name: "set", Type: "array", Items: "string", Desc: "CLI shorthand: pointer=JSON value, repeatable or comma separated"},
				{Name: "remove", Type: "array", Items: "string", Desc: "CLI shorthand: pointers to remove"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				ns := in.String("namespace")
				edits, err := collectEdits(in)
				if err != nil {
					return nil, err
				}
				d, err := getDraft(ctx, x, ns)
				if err != nil {
					return nil, err
				}
				changes, cerr := buildChanges(d.Document, edits)
				if cerr != nil {
					return nil, Fail("usage", "%v", cerr)
				}
				var out any
				_, err = x.Send(ctx, Request{Method: http.MethodPatch, Path: nsPath(ns, "/draft"),
					Body: map[string]any{"base_revision": d.Revision, "changes": changes}}, &out)
				if x.DryRun {
					return map[string]any{"base_revision": d.Revision, "changes": changes}, err
				}
				return out, err
			},
		},
		{
			Name: "config.draft.validate", Summary: "Check a document against the namespace's schema and rules",
			Help:     "Asks Config whether a document is valid without saving it. With no document it validates the current draft.",
			Examples: []string{"otomo config draft validate economy", "otomo config draft validate economy --file economy.json"},
			MinRole:  "live_ops", Idempotent: true,
			Params: []Param{pNS(1),
				{Name: "document", Type: "object", Desc: "Document to check (default: the current draft)"},
				{Name: "file", Type: "string", Desc: "Path to a JSON file to check, or - for stdin"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				ns := in.String("namespace")
				doc, err := readDocArg(in)
				if err != nil {
					return nil, err
				}
				if doc == nil {
					d, err := getDraft(ctx, x, ns)
					if err != nil {
						return nil, err
					}
					doc = d.Document
				}
				var out any
				return out, x.SendRead(ctx, Request{Method: http.MethodPost, Path: nsPath(ns, "/draft/validate"), Body: map[string]any{"document": doc}}, &out)
			},
		},
		{
			Name: "config.versions.list", Summary: "List a namespace's versions, newest first",
			Help:     "A version is a frozen copy of the draft. Releases are built from versions.",
			Examples: []string{"otomo config versions list economy --limit 5"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{pNS(1), {Name: "limit", Type: "integer", Desc: "How many (1-100)", Default: int64(20)},
				{Name: "before", Type: "integer", Desc: "Only versions below this number (paging)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				q := url.Values{"limit": {strconv.FormatInt(in.Int("limit", 20), 10)}}
				if b := in.Int("before", 0); b > 0 {
					q.Set("before", strconv.FormatInt(b, 10))
				}
				return x.GetRaw(ctx, nsPath(in.String("namespace"), "/versions"), q)
			},
		},
		{
			Name: "config.versions.create", Summary: "Freeze the current draft as a new version",
			Help:     "Cuts a version from the draft as it is now, so it can go into a release. Refused when the draft equals the latest version (nothing to do) or is invalid.",
			Examples: []string{"otomo config versions create economy --message 'Gold price 120' --env staging"},
			MinRole:  "live_ops", Write: true,
			Params: []Param{pNS(1), {Name: "message", Type: "string", Desc: "What changed, in plain words (default: generated from the diff)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				ns := in.String("namespace")
				d, err := getDraft(ctx, x, ns)
				if err != nil {
					return nil, err
				}
				msg := strings.TrimSpace(in.String("message"))
				if msg == "" {
					msg = fmt.Sprintf("Update %s (draft revision %d)", ns, d.Revision)
				}
				var out any
				_, err = x.Send(ctx, Request{Method: http.MethodPost, Path: nsPath(ns, "/versions"), Body: map[string]any{"message": msg, "revision": d.Revision}}, &out)
				return out, err
			},
		},
	}
}

func boolQuery(k string, v bool) url.Values {
	if !v {
		return nil
	}
	return url.Values{k: {"1"}}
}

func archiveRun(action string) func(context.Context, *Exec, Args) (any, error) {
	return func(ctx context.Context, x *Exec, in Args) (any, error) {
		body := map[string]any{}
		if r := strings.TrimSpace(in.String("reason")); r != "" {
			body["reason"] = r
		}
		var out any
		_, err := x.Send(ctx, Request{Method: http.MethodPost, Path: nsPath(in.String("namespace"), "/"+action), Body: body}, &out)
		return out, err
	}
}

// collectEdits merges --changes, --set and --remove into one edit list.
func collectEdits(in Args) ([]any, error) {
	var edits []any
	if arr, ok := in["changes"].([]any); ok {
		edits = append(edits, arr...)
	}
	if arr, ok := in["set"].([]any); ok {
		for _, raw := range arr {
			s, _ := raw.(string)
			i := strings.Index(s, "=")
			if i <= 0 {
				return nil, Fail("usage", "--set %q must be /pointer=value", s)
			}
			var v any
			if err := json.Unmarshal([]byte(s[i+1:]), &v); err != nil {
				v = s[i+1:] // a bare word is a string
			}
			edits = append(edits, map[string]any{"op": "set", "pointer": s[:i], "value": v})
		}
	}
	if arr, ok := in["remove"].([]any); ok {
		for _, raw := range arr {
			s, _ := raw.(string)
			edits = append(edits, map[string]any{"op": "remove", "pointer": s})
		}
	}
	if len(edits) == 0 {
		return nil, Fail("usage", "give at least one edit with --set, --remove or --changes")
	}
	return edits, nil
}

// ---------------------------------------------------------------------------
// Releases
// ---------------------------------------------------------------------------

type manifest struct {
	Config map[string]struct {
		Version int64 `json:"version"`
	} `json:"config"`
	Packs []manifestEntry `json:"packs"`
	// Assets is every asset of a release written since assets were typed; Packs is then
	// only the legacy subset (Godot packs for any platform). Nil for an older release.
	Assets           *[]manifestEntry `json:"assets"`
	MinClientVersion string           `json:"min_client_version"`
}

type manifestEntry struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// assets is the release's whole asset selection: "assets" when the manifest has it,
// otherwise "packs". Reading only "packs" from a newer release would drop every asset
// that is not a Godot pack for any platform from a selection built on it.
func (m manifest) assets() []manifestEntry {
	if m.Assets != nil {
		return *m.Assets
	}
	return m.Packs
}

// releaseRow is one row of a channel's release history. Config sends the manifests only
// when asked (include=manifests), so Manifest is nil for a row read without them, or
// from a Config too old to send them; a release built on such a row would know nothing
// of what the head carries.
type releaseRow struct {
	ReleaseID        int64     `json:"release_id"`
	Channel          string    `json:"channel"`
	Message          string    `json:"message"`
	MinClientVersion string    `json:"min_client_version"`
	CreatedBy        string    `json:"created_by"`
	CreatedAt        string    `json:"created_at"`
	IsHead           bool      `json:"is_head"`
	Manifest         *manifest `json:"manifest,omitempty"`
	ServerManifest   *manifest `json:"server_manifest,omitempty"`
	// ClientUpdate is the release's update gate, or JSON null when it has none.
	ClientUpdate json.RawMessage `json:"client_update,omitempty"`
}

type releasePage struct {
	HeadReleaseID int64        `json:"head_release_id"`
	Releases      []releaseRow `json:"releases"`
	NextBefore    *int64       `json:"next_before"`
}

func releasesPath(ch string) string {
	return configBase + "/channels/" + url.PathEscape(ch) + "/releases"
}

func releaseHistory(ctx context.Context, x *Exec, ch string, before, limit int64) (releasePage, error) {
	return releaseHistoryPage(ctx, x, ch, before, limit, false)
}

// releaseHistoryPage reads a page of history; withManifests asks for each row's manifests.
func releaseHistoryPage(ctx context.Context, x *Exec, ch string, before, limit int64, withManifests bool) (releasePage, error) {
	q := url.Values{"limit": {strconv.FormatInt(limit, 10)}}
	if before > 0 {
		q.Set("before", strconv.FormatInt(before, 10))
	}
	if withManifests {
		q.Set("include", "manifests")
	}
	var p releasePage
	return p, x.Get(ctx, releasesPath(ch), q, &p)
}

// channelHead returns the head release (nil when the channel has none), with its
// manifests when Config sends them.
func channelHead(ctx context.Context, x *Exec, ch string) (*releaseRow, int64, error) {
	p, err := releaseHistoryPage(ctx, x, ch, 0, 1, true)
	if err != nil {
		return nil, 0, err
	}
	if p.HeadReleaseID == 0 {
		return nil, 0, nil
	}
	for i := range p.Releases {
		if p.Releases[i].ReleaseID == p.HeadReleaseID {
			return &p.Releases[i], p.HeadReleaseID, nil
		}
	}
	q, err := releaseHistoryPage(ctx, x, ch, p.HeadReleaseID+1, 1, true)
	if err != nil {
		return nil, 0, err
	}
	for i := range q.Releases {
		if q.Releases[i].ReleaseID == p.HeadReleaseID {
			return &q.Releases[i], p.HeadReleaseID, nil
		}
	}
	return nil, p.HeadReleaseID, Fail("internal", "channel %s names head %d but it is not in its history", ch, p.HeadReleaseID)
}

// Suggestion is a ready-to-publish release: the server's when it offers one, else
// computed here from the channel head and every namespace's latest version.
type Suggestion struct {
	Source           string           `json:"source"` // server | local
	Channel          string           `json:"channel"`
	BaseReleaseID    int64            `json:"base_release_id"`
	Label            string           `json:"label"`
	Message          string           `json:"message"`
	MinClientVersion string           `json:"min_client_version"`
	Versions         []map[string]any `json:"versions"`
	Packs            []map[string]any `json:"packs"`
	Changes          []map[string]any `json:"changes"`
	Warnings         []string         `json:"warnings,omitempty"`
	// ClientUpdate is the head's update gate, carried into the release unchanged so a
	// publish never turns it off as a side effect.
	ClientUpdate json.RawMessage `json:"client_update,omitempty"`
	// ConfirmRemovals is --confirm_removals: the person agreed to a release that removes
	// every asset of the head, or its update gate.
	ConfirmRemovals bool `json:"confirm_removals,omitempty"`
}

func (s Suggestion) body() map[string]any {
	b := map[string]any{
		"base_release_id": s.BaseReleaseID, "versions": s.Versions, "packs": s.Packs,
		"min_client_version": s.MinClientVersion, "message": s.Message,
	}
	if len(s.ClientUpdate) > 0 && string(s.ClientUpdate) != "null" {
		b["client_update"] = s.ClientUpdate
	}
	if s.ConfirmRemovals {
		b["confirm_removals"] = true
	}
	return b
}

// suggestRelease asks GET /api/admin/config/releases/suggest?channel= and falls back
// to composing locally when the route is absent (404/405/501) or answers a shape this
// CLI does not understand.
//
// The Config service's route (services/config/internal/api/suggest.go) describes a
// selection rather than returning one: it answers base_release_id, next_version,
// suggested_message, changes and warnings, but no versions or packs. So the selection
// is composed locally first and sent as `versions=ns:n,...`, and the server's message,
// minimum client version, changes and warnings are laid over it; a namespace the server
// reports as removed (archived since the head) is left out of the versions, as the
// admin UI does. An answer computed against a different head is ignored. A server that
// returns a full selection (versions, label, message) is still taken as it is.
func suggestRelease(ctx context.Context, x *Exec, ch string, only []string) (Suggestion, error) {
	if len(only) > 0 {
		return composeLocal(ctx, x, ch, only)
	}
	local, err := composeLocal(ctx, x, ch, nil)
	if err != nil {
		return Suggestion{}, err
	}
	var srv struct {
		BaseReleaseID    *int64           `json:"base_release_id"`
		Label            string           `json:"label"`
		VersionLabel     string           `json:"version_label"`
		Message          string           `json:"message"`
		MinClientVersion string           `json:"min_client_version"`
		Versions         []map[string]any `json:"versions"`
		Packs            []map[string]any `json:"packs"`
		Changes          []map[string]any `json:"changes"`
		// The Config service's shape.
		NextVersion      string   `json:"next_version"`
		SuggestedMessage string   `json:"suggested_message"`
		Warnings         []string `json:"warnings"`
	}
	q := url.Values{"channel": {ch}}
	if vs := local.versionsQuery(); vs != "" {
		q.Set("versions", vs)
	}
	resp, e := x.Client.Do(ctx, Request{Method: http.MethodGet, Path: configBase + "/releases/suggest", Query: q})
	switch {
	case e == nil && json.Unmarshal(resp.Body, &srv) == nil && srv.BaseReleaseID != nil && srv.Versions != nil:
		label := srv.Label
		if label == "" {
			label = srv.VersionLabel
		}
		if srv.Packs == nil {
			srv.Packs = []map[string]any{}
		}
		return Suggestion{Source: "server", Channel: ch, BaseReleaseID: *srv.BaseReleaseID, Label: label, Message: srv.Message,
			MinClientVersion: srv.MinClientVersion, Versions: srv.Versions, Packs: srv.Packs, Changes: srv.Changes, Warnings: srv.Warnings,
			ClientUpdate: local.ClientUpdate}, nil
	case e == nil && srv.BaseReleaseID != nil && srv.SuggestedMessage != "" && *srv.BaseReleaseID == local.BaseReleaseID:
		s := local
		s.Source = "server"
		s.Message = srv.SuggestedMessage
		if srv.NextVersion != "" {
			s.MinClientVersion = srv.NextVersion
		}
		if srv.Changes != nil {
			s.Changes = srv.Changes
		}
		s.Warnings = srv.Warnings
		removed := map[string]bool{}
		for _, c := range srv.Changes {
			if c["status"] == "removed" {
				if ns, ok := c["namespace"].(string); ok {
					removed[ns] = true
				}
			}
		}
		if len(removed) > 0 {
			kept := []map[string]any{}
			for _, v := range s.Versions {
				if ns, _ := v["namespace"].(string); !removed[ns] {
					kept = append(kept, v)
				}
			}
			s.Versions = kept
		}
		return s, nil
	case e != nil && e.Upstream != nil && (e.Upstream.Status == 404 || e.Upstream.Status == 405 || e.Upstream.Status == 501):
		// No suggest route on this server: compose locally.
	case e != nil && e.ExitCode != ExitNotFound:
		return Suggestion{}, e
	}
	return local, nil
}

// versionsQuery is the selection as the suggest route's `versions` parameter.
func (s Suggestion) versionsQuery() string {
	parts := make([]string, 0, len(s.Versions))
	for _, v := range s.Versions {
		ns, _ := v["namespace"].(string)
		if ns == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s:%v", ns, v["version"]))
	}
	return strings.Join(parts, ",")
}

func composeLocal(ctx context.Context, x *Exec, ch string, only []string) (Suggestion, error) {
	head, headID, err := channelHead(ctx, x, ch)
	if err != nil {
		return Suggestion{}, err
	}
	current := map[string]int64{}
	s := Suggestion{Source: "local", Channel: ch, BaseReleaseID: headID, Packs: []map[string]any{}, Changes: []map[string]any{}}
	if head != nil && head.Manifest == nil {
		return Suggestion{}, Fail("internal", "Config did not send the manifest of %s's head release %d, so a release built on it would drop everything the head carries", ch, headID).
			WithHint("Update Config to a version whose release history answers include=manifests; nothing was published.")
	}
	if head != nil {
		s.ClientUpdate = head.ClientUpdate
		for ns, v := range head.Manifest.Config {
			current[ns] = v.Version
		}
		if head.ServerManifest != nil {
			for ns, v := range head.ServerManifest.Config {
				current[ns] = v.Version
			}
		}
		// The selection goes out under "packs", the name every Config version accepts;
		// a Config with assets reads it as its deprecated alias for "assets".
		for _, p := range head.Manifest.assets() {
			s.Packs = append(s.Packs, map[string]any{"sha256": p.SHA256})
		}
		s.MinClientVersion = head.MinClientVersion
	}
	nss, err := listNamespaces(ctx, x, false)
	if err != nil {
		return Suggestion{}, err
	}
	pick := map[string]bool{}
	for _, n := range only {
		pick[n] = true
	}
	next := map[string]int64{}
	for k, v := range current {
		next[k] = v
	}
	var parts []string
	for _, n := range nss {
		if n.LatestVersion == nil || (len(only) > 0 && !pick[n.Name]) {
			continue
		}
		was, had := current[n.Name]
		if had && was == *n.LatestVersion {
			continue
		}
		next[n.Name] = *n.LatestVersion
		change := map[string]any{"namespace": n.Name, "to": *n.LatestVersion}
		if had {
			change["from"] = was
			parts = append(parts, fmt.Sprintf("%s v%d→v%d", n.Name, was, *n.LatestVersion))
		} else {
			change["from"] = nil
			parts = append(parts, fmt.Sprintf("%s v%d (new)", n.Name, *n.LatestVersion))
		}
		s.Changes = append(s.Changes, change)
		delete(pick, n.Name)
	}
	for n := range pick {
		if _, inHead := current[n]; !inHead {
			return Suggestion{}, Fail("not_found", "namespace %q has no version to release (cut one with `otomo config versions create %s`)", n, n)
		}
	}
	names := make([]string, 0, len(next))
	for k := range next {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		s.Versions = append(s.Versions, map[string]any{"namespace": k, "version": next[k]})
	}
	sort.Strings(parts)
	s.Label = fmt.Sprintf("%s-r%d", ch, headID+1)
	if len(parts) == 0 {
		s.Message = "No config changes since release " + strconv.FormatInt(headID, 10)
	} else {
		s.Message = s.Label + ": " + strings.Join(parts, ", ")
	}
	if s.Versions == nil {
		s.Versions = []map[string]any{}
	}
	return s, nil
}

func liveIsAdmin(in Args) string {
	if in.String("channel") == "live" || in.String("to") == "live" {
		return "admin"
	}
	return ""
}

// pConfirmRemovals is the flag a release that takes away every asset of the channel
// head, or its update gate, must carry; Config refuses such a release without it
// (422 removals_unconfirmed).
var pConfirmRemovals = Param{Name: "confirm_removals", Type: "boolean",
	Desc: "Agree that this release removes every content asset of the channel head, or its update gate (clients then delete that content, or are no longer asked to update). Only after the person agreed"}

func releaseCommands() []*Command {
	pOnly := Param{Name: "namespaces", Type: "array", Items: "string", Desc: "Only these namespaces (default: every namespace with a newer version than the channel head)"}
	return []*Command{
		{
			Name: "config.releases.history", Summary: "List a channel's releases, newest first",
			Help:     "Shows the releases of a channel and which one is the head (what clients get now). After a rollback the head is not the newest row.",
			Examples: []string{"otomo config releases history --channel live --limit 5"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{pChannel(true), {Name: "limit", Type: "integer", Default: int64(10), Desc: "How many (1-100)"},
				{Name: "before", Type: "integer", Desc: "Only releases below this id (paging)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				return releaseHistory(ctx, x, in.String("channel"), in.Int("before", 0), in.Int("limit", 10))
			},
		},
		{
			Name: "config.releases.suggest", Summary: "Suggest the next release for a channel (no version typing)",
			Help:     "Works out what a release would contain: every namespace whose latest version is newer than the channel head, a label and a message. Uses the server's suggestion when it has one, otherwise computes it locally. Changes nothing.",
			Examples: []string{"otomo config releases suggest --channel staging", "otomo config releases suggest --channel dev --namespaces economy,announcements --json"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{pChannel(true), pOnly},
			Output: map[string]any{"type": "object", "properties": map[string]any{"source": map[string]any{"enum": []string{"server", "local"}}, "base_release_id": map[string]any{"type": "integer"}, "versions": map[string]any{"type": "array"}, "message": map[string]any{"type": "string"}}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				return suggestRelease(ctx, x, in.String("channel"), stringList(in["namespaces"]))
			},
		},
		{
			Name: "config.releases.compose", Summary: "Show the exact publish request a release would send",
			Help:     "Like suggest, but prints the request body publish would send, with any overrides applied. Changes nothing.",
			Examples: []string{"otomo config releases compose --channel staging --message 'Spring event'"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{pChannel(true), pOnly,
				{Name: "message", Type: "string", Desc: "Release message (default: suggested)"},
				{Name: "min_client_version", Type: "string", Desc: "Minimum client version (default: the head's)"}, pConfirmRemovals},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				s, err := composeFor(ctx, x, in)
				if err != nil {
					return nil, err
				}
				return map[string]any{"suggestion": s, "request": map[string]any{"method": "POST", "path": releasesPath(s.Channel), "body": s.body()}}, nil
			},
		},
		{
			Name: "config.releases.publish", Summary: "Publish a release to a channel",
			Help: "Publishes the suggested release (or the namespaces you name) to a channel. dev and staging need live_ops; live is what players receive and needs admin, explicit --env for production, and confirmation. If someone published meanwhile it is refused (stale_release) instead of overwriting their release.",
			Examples: []string{
				"otomo config releases publish --channel staging --env staging --dry-run",
				"otomo config releases publish --channel staging --env staging --yes",
				"otomo config releases publish --channel live --env production --message 'Spring event' --yes"},
			MinRole: "live_ops", RoleFor: liveIsAdmin, Write: true,
			DestructiveIf: func(in Args) bool { return in.String("channel") == "live" },
			Params: []Param{pChannel(true), pOnly,
				{Name: "message", Type: "string", Desc: "Release message (default: suggested from the changes)"},
				{Name: "min_client_version", Type: "string", Desc: "Minimum client version (default: the head's)"}, pConfirmRemovals},
			Example: map[string]any{"channel": "staging", "namespaces": []string{"economy"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				s, err := composeFor(ctx, x, in)
				if err != nil {
					return nil, err
				}
				if len(s.Changes) == 0 && s.Source == "local" && !in.Has("min_client_version") {
					return nil, Fail("conflict", "nothing to publish: every namespace on %s is already at its latest version", s.Channel).
						WithHint("Cut a version first (`otomo config versions create <ns>`), or check `otomo config releases suggest --channel " + s.Channel + "`.")
				}
				var out any
				_, err = x.Send(ctx, Request{Method: http.MethodPost, Path: releasesPath(s.Channel), Body: s.body()}, &out)
				if x.DryRun {
					return s, err
				}
				return out, err
			},
		},
		{
			Name: "config.releases.promote", Summary: "Copy the lower channel's head onto a channel (dev→staging, staging→live)",
			Help:     "Promotes what was tested: staging gets dev's head, live gets staging's head. Admin only. Refused when the target already has that content.",
			Examples: []string{"otomo config releases promote --to staging --env staging --yes", "otomo config releases promote --to live --env production --dry-run"},
			MinRole:  "admin", Write: true,
			DestructiveIf: func(in Args) bool { return in.String("to") == "live" },
			Params: []Param{{Name: "to", Type: "string", Required: true, Enum: []string{"staging", "live"}, Desc: "Channel to promote into"},
				{Name: "message", Type: "string", Desc: "Release message (default: generated)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				to := in.String("to")
				from := lowerChannel[to]
				src, srcID, err := channelHead(ctx, x, from)
				if err != nil {
					return nil, err
				}
				if src == nil {
					return nil, Fail("not_found", "channel %s has no release to promote", from)
				}
				_, baseID, err := channelHead(ctx, x, to)
				if err != nil {
					return nil, err
				}
				msg := in.String("message")
				if msg == "" {
					msg = fmt.Sprintf("Promote %s release %d to %s", from, srcID, to)
				}
				body := map[string]any{"base_release_id": baseID, "message": msg}
				var out any
				_, err = x.Send(ctx, Request{Method: http.MethodPost, Path: configBase + "/channels/" + to + "/promote", Query: url.Values{"from": {from}}, Body: body}, &out)
				if x.DryRun {
					return map[string]any{"from": from, "from_release": src, "to": to, "base_release_id": baseID}, err
				}
				return out, err
			},
		},
		{
			Name: "config.releases.rollback", Summary: "Make an earlier release the channel head again",
			Help:     "Moves the channel's head back to an earlier release (by default the one before the current head). Nothing is deleted; clients get the earlier content on their next check. Admin only, always confirmed.",
			Examples: []string{"otomo config releases rollback --channel staging --env staging --dry-run", "otomo config releases rollback --channel live --to 41 --env production --yes"},
			MinRole:  "admin", Write: true, Destructive: true,
			Params: []Param{pChannel(true), {Name: "to", Type: "integer", Desc: "Release id to make head (default: the release before the head)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				ch := in.String("channel")
				head, headID, err := channelHead(ctx, x, ch)
				if err != nil {
					return nil, err
				}
				if head == nil {
					return nil, Fail("not_found", "channel %s has no releases", ch)
				}
				target := in.Int("to", 0)
				if target == 0 {
					p, err := releaseHistory(ctx, x, ch, headID, 1)
					if err != nil {
						return nil, err
					}
					if len(p.Releases) == 0 {
						return nil, Fail("not_found", "release %d is the first on %s; there is nothing to roll back to", headID, ch)
					}
					target = p.Releases[0].ReleaseID
				}
				body := map[string]any{"release_id": target, "base_release_id": headID}
				var out any
				_, err = x.Send(ctx, Request{Method: http.MethodPost, Path: configBase + "/channels/" + url.PathEscape(ch) + "/rollback", Body: body}, &out)
				if x.DryRun {
					return map[string]any{"channel": ch, "current_head": headID, "rollback_to": target}, err
				}
				return out, err
			},
		},
	}
}

func composeFor(ctx context.Context, x *Exec, in Args) (Suggestion, error) {
	s, err := suggestRelease(ctx, x, in.String("channel"), stringList(in["namespaces"]))
	if err != nil {
		return s, err
	}
	if m := strings.TrimSpace(in.String("message")); m != "" {
		s.Message = m
	}
	if in.Has("min_client_version") {
		s.MinClientVersion = in.String("min_client_version")
		if gate := gateMinimum(s.ClientUpdate); gate != "" && gate != s.MinClientVersion {
			return s, Fail("usage", "the %s head has an update gate whose minimum is %s; a release keeps the gate, so its min_client_version stays %s", s.Channel, gate, gate).
				WithHint("Change the minimum on the update gate itself (the admin website's Client update page), then publish.")
		}
	}
	s.ConfirmRemovals = in.Bool("confirm_removals", false)
	return s, nil
}

// gateMinimum is an update gate's default minimum version, "" for no gate.
func gateMinimum(raw json.RawMessage) string {
	var g struct {
		MinVersion map[string]string `json:"min_version"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &g) != nil {
		return ""
	}
	return g.MinVersion["default"]
}

func stringList(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Proposals
// ---------------------------------------------------------------------------

func proposalPath(id int64, action string) string {
	p := configBase + "/proposals/" + strconv.FormatInt(id, 10)
	if action != "" {
		p += "/" + action
	}
	return p
}

func proposalCommands() []*Command {
	pID := Param{Name: "id", Type: "integer", Required: true, Positional: 1, Desc: "Proposal id"}
	return []*Command{
		{
			Name: "config.proposals.list", Summary: "List change proposals",
			Help:     "Proposals are how live_ops asks an admin to publish, promote or roll back on channels that need approval.",
			Examples: []string{"otomo config proposals list --status pending"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{{Name: "status", Type: "string", Enum: []string{"pending", "approved", "rejected", "withdrawn", "applied", "failed", "stale"}, Desc: "Only this status"},
				pChannel(false), {Name: "limit", Type: "integer", Default: int64(20), Desc: "How many"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				q := url.Values{"limit": {strconv.FormatInt(in.Int("limit", 20), 10)}}
				for _, k := range []string{"status", "channel"} {
					if v := in.String(k); v != "" {
						q.Set(k, v)
					}
				}
				return x.GetRaw(ctx, configBase+"/proposals", q)
			},
		},
		{
			Name: "config.proposals.get", Summary: "Show one proposal with its diff",
			Help:     "Shows a proposal, the changes it would make and whether the channel moved since it was made.",
			Examples: []string{"otomo config proposals get 12"},
			MinRole:  "viewer", Idempotent: true, Params: []Param{pID},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				return x.GetRaw(ctx, proposalPath(in.Int("id", 0), ""), nil)
			},
		},
		{
			Name: "config.proposals.create", Summary: "Propose a release, promotion or rollback for an admin to approve",
			Help:     "Builds the same request publish, promote or rollback would send and files it as a proposal instead. An admin approves or rejects it.",
			Examples: []string{"otomo config proposals create --kind release --channel live --message 'Spring event' --env production", "otomo config proposals create --kind rollback --channel live --env production"},
			MinRole:  "live_ops", Write: true,
			Params: []Param{{Name: "kind", Type: "string", Required: true, Enum: []string{"release", "promote", "rollback"}, Desc: "What to propose"},
				pChannel(true), pNSList(), {Name: "message", Type: "string", Desc: "Message (release/promote)"},
				{Name: "to", Type: "integer", Desc: "Rollback target release id (default: the one before the head)"}, pConfirmRemovals},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				ch, kind := in.String("channel"), in.String("kind")
				var payload map[string]any
				switch kind {
				case "release":
					s, err := composeFor(ctx, x, in)
					if err != nil {
						return nil, err
					}
					payload = s.body()
				case "promote":
					if _, ok := lowerChannel[ch]; !ok {
						return nil, Fail("usage", "channel %s has no lower channel to promote from", ch)
					}
					_, baseID, err := channelHead(ctx, x, ch)
					if err != nil {
						return nil, err
					}
					payload = map[string]any{"base_release_id": baseID, "message": in.String("message")}
				case "rollback":
					_, headID, err := channelHead(ctx, x, ch)
					if err != nil {
						return nil, err
					}
					target := in.Int("to", 0)
					if target == 0 {
						p, err := releaseHistory(ctx, x, ch, headID, 1)
						if err != nil {
							return nil, err
						}
						if len(p.Releases) == 0 {
							return nil, Fail("not_found", "nothing to roll back to on %s", ch)
						}
						target = p.Releases[0].ReleaseID
					}
					payload = map[string]any{"release_id": target, "base_release_id": headID}
				}
				body := map[string]any{"kind": kind, "channel": ch, "payload": payload}
				var out any
				_, err := x.Send(ctx, Request{Method: http.MethodPost, Path: configBase + "/proposals", Body: body}, &out)
				if x.DryRun {
					return body, err
				}
				return out, err
			},
		},
		{
			Name: "config.proposals.approve", Summary: "Approve and apply a proposal (admin)",
			Help:     "Applies the proposal as its author asked. Refused if the channel moved since it was made.",
			Examples: []string{"otomo config proposals approve 12 --env production --yes"},
			MinRole:  "admin", Write: true, Destructive: true, Params: []Param{pID},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				var out any
				_, err := x.Send(ctx, Request{Method: http.MethodPost, Path: proposalPath(in.Int("id", 0), "approve")}, &out)
				return out, err
			},
		},
		{
			Name: "config.proposals.reject", Summary: "Reject a proposal with a reason (admin)",
			Help:     "Closes the proposal without applying it.",
			Examples: []string{"otomo config proposals reject 12 --reason 'wait for QA'"},
			MinRole:  "admin", Write: true, Idempotent: true,
			Params: []Param{pID, {Name: "reason", Type: "string", Required: true, Desc: "Why it was rejected"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				var out any
				_, err := x.Send(ctx, Request{Method: http.MethodPost, Path: proposalPath(in.Int("id", 0), "reject"), Body: map[string]any{"reason": in.String("reason")}}, &out)
				return out, err
			},
		},
		{
			Name: "config.proposals.withdraw", Summary: "Withdraw your own pending proposal",
			Help:     "Closes a pending proposal its author no longer wants.",
			Examples: []string{"otomo config proposals withdraw 12"},
			MinRole:  "live_ops", Write: true, Idempotent: true, Params: []Param{pID},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				var out any
				_, err := x.Send(ctx, Request{Method: http.MethodPost, Path: proposalPath(in.Int("id", 0), "withdraw")}, &out)
				return out, err
			},
		},
	}
}

func pNSList() Param {
	return Param{Name: "namespaces", Type: "array", Items: "string", Desc: "Release only: only these namespaces"}
}
