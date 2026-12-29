// Release suggestion: GET /api/admin/config/releases/suggest?channel=<ch>.
//
// The release form used to start blank, so staff retyped the minimum client version and
// invented a message every time. This read answers both from what Config already knows:
// the channel head, the versions about to be published and the key-level difference
// between them. The rules live in internal/suggest; this file reads the store and
// translates the query.
//
// Optional query parameters mirror the form's choices so the answer follows them:
//
//	versions=<ns>:<n>,...   the version per namespace; n=0 or "none" leaves it out.
//	                        Absent namespaces default to their latest version.
//	assets=<sha256>,...     the checked assets. Absent means the head's assets; present
//	                        and empty (assets=) means none, which is a removal of all of
//	                        the head's assets and is reported as one.
//	packs=<sha256>,...      the deprecated name for assets=.
//	min_client_version=x.y.z the value the form would send. Absent means the head's.
//
// The response never contains document values, only names, paths and counts.

package api

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/otomo-live/otomo/services/config/internal/diff"
	"github.com/otomo-live/otomo/services/config/internal/store"
	"github.com/otomo-live/otomo/services/config/internal/suggest"
)

// suggestPath is registered in both the route table and Handlers.implemented.
const suggestPath = "/api/admin/config/releases/suggest"

// maxSuggestQuery bounds the raw query so a hostile caller cannot make the handler
// parse megabytes; a hundred namespaces fit in a fraction of it.
const maxSuggestQuery = 16 << 10

// maxSuggestDiffs bounds how many version pairs one request diffs (two reads each).
const maxSuggestDiffs = 200

// suggestResponse is suggest.Result plus the head the suggestion was computed against,
// which is the base_release_id a publish of the same selection must send.
type suggestResponse struct {
	Channel       string `json:"channel"`
	BaseReleaseID int64  `json:"base_release_id"`
	HeadMessage   string `json:"head_message"`
	suggest.Result
}

func (h *Handlers) suggestRelease(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ch := q.Get("channel")
	if !validChannel(ch) {
		WriteError(w, r, http.StatusBadRequest, "validation_failed",
			"channel must be one of dev, staging or live")
		return
	}
	if len(r.URL.RawQuery) > maxSuggestQuery {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "query is too long")
		return
	}
	chosen, ok := parseSuggestVersions(q.Get("versions"))
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "validation_failed",
			"versions must look like name:3,other:none")
		return
	}
	if h.Store == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}
	ctx := r.Context()

	gate, err := h.Store.HeadGate(ctx, ch)
	if err != nil && !errors.Is(err, store.ErrChannelNotFound) {
		h.internalError(w, r, err)
		return
	}
	headMessage := ""
	if gate.ReleaseID != 0 {
		_, rows, _, err := h.Store.ListReleases(ctx, ch, nil, 1)
		// The head may not be the newest row after a rollback; the message is a nicety,
		// so a mismatch simply leaves it empty.
		if err == nil && len(rows) == 1 && rows[0].ReleaseID == gate.ReleaseID {
			headMessage = rows[0].Message
		}
	}

	namespaces, err := h.Store.ListNamespaces(ctx, false)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	headVersion := make(map[string]int, len(gate.Versions))
	for _, v := range gate.Versions {
		headVersion[v.Namespace] = v.Version
	}

	in := suggest.Input{
		Channel:              ch,
		HeadReleaseID:        gate.ReleaseID,
		HeadMinClientVersion: gate.MinClientVersion,
		MinClientVersion:     strings.TrimSpace(q.Get("min_client_version")),
	}

	seen := make(map[string]bool, len(namespaces))
	diffs := 0
	for _, ns := range namespaces {
		seen[ns.Name] = true
		to := 0
		if ns.LatestVersion != nil {
			to = *ns.LatestVersion
		}
		if v, set := chosen[ns.Name]; set {
			to = v
		}
		change := suggest.NamespaceChange{
			Namespace: ns.Name, Audience: ns.Audience,
			FromVersion: headVersion[ns.Name], ToVersion: to,
		}
		if change.FromVersion != 0 && to != 0 && change.FromVersion != to && diffs < maxSuggestDiffs {
			diffs++
			change.Ops = h.diffVersionPair(r, ns.Name, change.FromVersion, to)
		}
		in.Namespaces = append(in.Namespaces, change)
	}
	// A namespace the head serves but the active list no longer has (archived) drops out.
	for name, v := range headVersion {
		if !seen[name] {
			in.Namespaces = append(in.Namespaces, suggest.NamespaceChange{
				Namespace: name, Audience: "client", FromVersion: v,
			})
		}
	}
	sort.Slice(in.Namespaces, func(i, j int) bool { return in.Namespaces[i].Namespace < in.Namespaces[j].Namespace })

	// assets= is the name; packs= the deprecated alias, read when assets= is absent. A
	// parameter that is present but empty is a selection of nothing, not "the head's".
	sel, given := q.Get("assets"), q.Has("assets")
	if !given {
		sel, given = q.Get("packs"), q.Has("packs")
	}
	if err := h.fillPackChanges(r, gate, sel, given, &in); err != nil {
		h.internalError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, suggestResponse{
		Channel:       ch,
		BaseReleaseID: gate.ReleaseID,
		HeadMessage:   headMessage,
		Result:        suggest.Suggest(in),
	})
}

// diffVersionPair returns the key-level changes between two stored versions, or nil
// when either could not be read: the namespace is then reported as a new version
// without a count, which is true if less detailed.
func (h *Handlers) diffVersionPair(r *http.Request, ns string, from, to int) []diff.Change {
	a, err := h.Store.GetVersion(r.Context(), ns, from)
	if err != nil {
		return nil
	}
	b, err := h.Store.GetVersion(r.Context(), ns, to)
	if err != nil {
		return nil
	}
	changes, err := diff.Diff(a.Body, b.Body)
	if err != nil {
		return nil
	}
	return changes
}

// fillPackChanges compares the requested packs with the head's. Not given means the
// head's own selection, so nothing changes; given and empty means none, and every pack
// the head carries is reported removed.
func (h *Handlers) fillPackChanges(r *http.Request, gate store.HeadGate, raw string, given bool, in *suggest.Input) error {
	if !given {
		return nil
	}
	want := map[string]bool{}
	for _, sha := range strings.Split(raw, ",") {
		if sha = strings.TrimSpace(sha); packSHA256RE.MatchString(sha) {
			want[sha] = true
		}
	}
	have := map[string]bool{}
	for _, sha := range gate.AssetSHA256 {
		have[sha] = true
	}
	packs, err := h.assetStore().ListAssets(r.Context())
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, p := range packs {
		names[p.SHA256] = p.Name
	}
	label := func(sha string) string {
		if n := names[sha]; n != "" {
			return n
		}
		return sha[:12]
	}
	for sha := range want {
		if !have[sha] {
			in.PacksAdded = append(in.PacksAdded, label(sha))
		}
	}
	for sha := range have {
		if !want[sha] {
			in.PacksRemoved = append(in.PacksRemoved, label(sha))
		}
	}
	in.AllPacksRemoved = len(have) > 0 && len(want) == 0
	return nil
}

// parseSuggestVersions reads "ns:3,other:none". A bad pair rejects the whole value so a
// typo cannot silently suggest the wrong release.
func parseSuggestVersions(raw string) (map[string]int, bool) {
	out := map[string]int{}
	if raw == "" {
		return out, true
	}
	for _, pair := range strings.Split(raw, ",") {
		name, v, found := strings.Cut(pair, ":")
		if !found || !namespaceNameRE.MatchString(name) {
			return nil, false
		}
		if v == "none" {
			out[name] = 0
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, false
		}
		out[name] = n
	}
	return out, true
}
