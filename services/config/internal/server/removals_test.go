package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/api"
	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/schema"
)

type removalError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details struct {
			HeadReleaseID int64    `json:"head_release_id"`
			Removes       []string `json:"removes"`
			AssetsRemoved int      `json:"assets_removed"`
			Field         string   `json:"field"`
		} `json:"details"`
	} `json:"error"`
}

type historyRow struct {
	ReleaseID      int64            `json:"release_id"`
	ManifestSHA256 string           `json:"manifest_sha256"`
	ClientUpdate   json.RawMessage  `json:"client_update"`
	Manifest       *json.RawMessage `json:"manifest"`
	ServerManifest *json.RawMessage `json:"server_manifest"`
}

// TestPublishRemovalGuardThroughTheLiveServer is the guard against the release that took
// a channel's content away: a head with an asset and an update gate, and a publish that
// drops all of its assets, its gate, or both, is refused with 422 removals_unconfirmed
// unless the body confirms it. The head the release composer reads now carries its
// manifests, and the suggestion for an empty selection reports every pack removed.
func TestPublishRemovalGuardThroughTheLiveServer(t *testing.T) {
	db := openTestDB(t)
	lockDevHead(t, db)
	original := devHead(t, db)
	t.Cleanup(func() { restoreDevHead(t, db, original) })

	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	h := newHarness(t, nil, &api.Handlers{
		Store:   db,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Schemas: &schema.Cache{},
		Blobs:   blobs,
	})
	name := fmt.Sprintf("srv.removals_%d", time.Now().UnixNano())
	_, version, pack := publishFixture(t, db, blobs, name)
	viewer := h.token(t, []string{"viewer"}, nil)
	admin := h.token(t, []string{"admin"}, nil)
	const releases = "/api/admin/config/channels/dev/releases"

	publish := func(base int64, assets, extra string) response {
		body := fmt.Sprintf(`{"base_release_id":%d,"versions":[{"namespace":%q,"version":%d}],"assets":%s,`+
			`"min_client_version":"1.4.0","message":"removal guard test"%s}`, base, name, version, assets, extra)
		return h.doJSON(t, http.MethodPost, releases, admin, body)
	}
	withPack := fmt.Sprintf(`[{"sha256":%q}]`, pack.SHA256)

	// The head this test builds on: the pack, and an update gate. Whatever the shared dev
	// head carried before is replaced, so this first publish confirms its removals.
	resp := publish(original, withPack, `,"confirm_removals":true`)
	if resp.status != http.StatusCreated {
		t.Fatalf("publish the pack = %d (%s)", resp.status, resp.body)
	}
	var first gateRelease
	decodeInto(t, resp.body, &first)
	block := gateBlock("1.4.0", "Update to keep playing.")
	prev := h.doJSON(t, http.MethodPost, "/api/admin/config/channels/dev/client_update/preview", viewer,
		fmt.Sprintf(`{"base_release_id":%d,"min_client_version":"1.4.0","client_update":%s,"client":{"platform":"windows","version":"1.4.0"}}`,
			first.ReleaseID, block))
	var preview struct {
		PreviewID string `json:"preview_id"`
	}
	decodeInto(t, prev.body, &preview)
	resp = publish(first.ReleaseID, withPack, fmt.Sprintf(`,"client_update":%s,"preview_id":%q`, block, preview.PreviewID))
	if resp.status != http.StatusCreated {
		t.Fatalf("publish the gate = %d (%s)", resp.status, resp.body)
	}
	var head gateRelease
	decodeInto(t, resp.body, &head)
	if string(head.ClientUpdate) == "null" {
		t.Fatalf("the head has no gate: %s", resp.body)
	}

	refused := func(resp response, removes ...string) {
		t.Helper()
		var e removalError
		decodeInto(t, resp.body, &e)
		if resp.status != http.StatusUnprocessableEntity || e.Error.Code != "removals_unconfirmed" {
			t.Fatalf("status %d body %s, want 422 removals_unconfirmed", resp.status, resp.body)
		}
		if strings.Join(e.Error.Details.Removes, ",") != strings.Join(removes, ",") ||
			e.Error.Details.HeadReleaseID != head.ReleaseID || e.Error.Details.Field != "confirm_removals" {
			t.Errorf("details = %+v, want removes %v against head %d", e.Error.Details, removes, head.ReleaseID)
		}
		if strings.Contains(strings.Join(removes, ","), "assets") && e.Error.Details.AssetsRemoved != 1 {
			t.Errorf("assets_removed = %d, want 1", e.Error.Details.AssetsRemoved)
		}
	}

	// Each removal on its own, both together, and the deprecated "packs" spelling too.
	refused(publish(head.ReleaseID, `[]`, `,"client_update":`+block), "assets")
	refused(h.doJSON(t, http.MethodPost, releases, admin, fmt.Sprintf(
		`{"base_release_id":%d,"versions":[{"namespace":%q,"version":%d}],"packs":[],"min_client_version":"1.4.0","message":"x","client_update":%s}`,
		head.ReleaseID, name, version, block)), "assets")
	refused(publish(head.ReleaseID, withPack, ""), "client_update")
	refused(publish(head.ReleaseID, `[]`, ""), "assets", "client_update")
	refused(publish(head.ReleaseID, `[]`, `,"confirm_removals":false`), "assets", "client_update")
	if got := devHead(t, db); got != head.ReleaseID {
		t.Fatalf("a refused publish moved the head to %d", got)
	}

	// Keeping both is no removal and needs no flag; nor does a stale base, which the store
	// answers with its own 409.
	resp = publish(head.ReleaseID, withPack, `,"client_update":`+block)
	if resp.status != http.StatusCreated {
		t.Fatalf("publish keeping the pack and gate = %d (%s)", resp.status, resp.body)
	}
	var kept gateRelease
	decodeInto(t, resp.body, &kept)
	if r := publish(head.ReleaseID, `[]`, ""); r.status != http.StatusConflict {
		t.Errorf("stale removal = %d, want 409 (%s)", r.status, r.body)
	}

	// The release history carries the manifests only when asked, hashed as stated.
	plain := h.do(t, h.public, http.MethodGet, releases+"?limit=1", viewer)
	if strings.Contains(plain.body, `"manifest":`) {
		t.Errorf("history without include carries a manifest: %s", plain.body)
	}
	full := h.do(t, h.public, http.MethodGet, releases+"?limit=1&include=manifests", viewer)
	var page struct {
		HeadReleaseID int64        `json:"head_release_id"`
		Releases      []historyRow `json:"releases"`
	}
	decodeInto(t, full.body, &page)
	if full.status != http.StatusOK || len(page.Releases) != 1 || page.Releases[0].ReleaseID != kept.ReleaseID {
		t.Fatalf("history with manifests = %d %s", full.status, full.body)
	}
	row := page.Releases[0]
	if row.Manifest == nil || row.ServerManifest == nil {
		t.Fatalf("row has no manifests: %s", full.body)
	}
	sum := sha256.Sum256(*row.Manifest)
	if hex.EncodeToString(sum[:]) != row.ManifestSHA256 {
		t.Errorf("manifest does not hash to manifest_sha256 %s", row.ManifestSHA256)
	}
	if !strings.Contains(string(*row.Manifest), pack.SHA256) || !hasMember(t, *row.Manifest, "client_update") {
		t.Errorf("head manifest lacks the pack or the gate: %s", *row.Manifest)
	}
	if r := h.do(t, h.public, http.MethodGet, releases+"?include=all", viewer); r.status != http.StatusBadRequest {
		t.Errorf("include=all = %d, want 400", r.status)
	}

	// The suggestion for an empty selection says every pack goes, in its warning and in
	// packs_removed; an absent parameter still means "the head's packs".
	suggestPath := fmt.Sprintf("/api/admin/config/releases/suggest?channel=dev&versions=%s:%d", name, version)
	for _, param := range []string{"&assets=", "&packs="} {
		r := h.do(t, h.public, http.MethodGet, suggestPath+param, viewer)
		var got struct {
			PacksRemoved []string `json:"packs_removed"`
			Warnings     []string `json:"warnings"`
		}
		decodeInto(t, r.body, &got)
		// The message itself is pinned in internal/suggest; on a shared database it is
		// crowded with other tests' namespaces and truncated.
		if len(got.PacksRemoved) != 1 || !strings.Contains(strings.Join(got.Warnings, "|"), "Removes all 1 content pack") {
			t.Errorf("suggest%s = %s, want every pack reported removed", param, r.body)
		}
	}
	r := h.do(t, h.public, http.MethodGet, suggestPath, viewer)
	var absent struct {
		PacksRemoved []string `json:"packs_removed"`
	}
	decodeInto(t, r.body, &absent)
	if r.status != http.StatusOK || len(absent.PacksRemoved) != 0 {
		t.Errorf("suggest without a selection = %d, packs_removed %v, want none", r.status, absent.PacksRemoved)
	}

	// Confirmed, the removal is published.
	resp = publish(kept.ReleaseID, `[]`, `,"confirm_removals":true`)
	if resp.status != http.StatusCreated {
		t.Fatalf("confirmed removal = %d (%s)", resp.status, resp.body)
	}
	var gone gateRelease
	decodeInto(t, resp.body, &gone)
	if string(gone.ClientUpdate) != "null" || strings.Contains(string(gone.Manifest), pack.SHA256) {
		t.Errorf("confirmed removal kept something: %s", resp.body)
	}
}
