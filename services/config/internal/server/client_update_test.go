package server

import (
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

// gateBlock is 02-ops-gates §7's example with a given windows minimum.
func gateBlock(windows, message string) string {
	return fmt.Sprintf(`{"latest_version":"1.4.2","min_version":{"default":"1.4.0","windows":%q},`+
		`"launcher":"custom","action":{"type":"url","url":"https://downloads.example.com/game"},`+
		`"message":{"default":%q},"support_url":null,"store_links":{},"steam_appid":null}`, windows, message)
}

type gateRelease struct {
	ReleaseID      int64           `json:"release_id"`
	Manifest       json.RawMessage `json:"manifest"`
	ServerManifest json.RawMessage `json:"server_manifest"`
	ClientUpdate   json.RawMessage `json:"client_update"`
}

type gateError struct {
	Error struct {
		Code    string          `json:"code"`
		Details json.RawMessage `json:"details"`
	} `json:"error"`
}

func decodeInto(t *testing.T, raw string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

func hasMember(t *testing.T, doc json.RawMessage, member string) bool {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(doc, &m); err != nil {
		t.Fatalf("decode %s: %v", doc, err)
	}
	_, ok := m[member]
	return ok
}

// TestClientUpdateThroughTheLiveServer walks the update gate's authoring path end to end:
// an absent block changes nothing, a bad block names its field, the role split and the
// preview requirement hold, the preview renders the 426 a client gets, the block reaches
// the client manifest and never the server manifest, and a gate-only republish is
// audited as release.client_update.
func TestClientUpdateThroughTheLiveServer(t *testing.T) {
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
	name := fmt.Sprintf("srv.gate_%d", time.Now().UnixNano())
	_, version, _ := publishFixture(t, db, blobs, name)
	viewer := h.token(t, []string{"viewer"}, nil)
	liveOps := h.token(t, []string{"live_ops"}, nil)
	admin := h.token(t, []string{"admin"}, nil)
	const releases = "/api/admin/config/channels/dev/releases"

	publish := func(token string, base int64, extra string) response {
		body := fmt.Sprintf(`{"base_release_id":%d,"versions":[{"namespace":%q,"version":%d}],"packs":[],`+
			`"min_client_version":"1.4.0","message":"gate test"%s}`, base, name, version, extra)
		return h.doJSON(t, http.MethodPost, releases, token, body)
	}
	wantError := func(resp response, status int, code, field string) {
		t.Helper()
		var e gateError
		decodeInto(t, resp.body, &e)
		if resp.status != status || e.Error.Code != code || (field != "" && !strings.Contains(string(e.Error.Details), `"field":"`+field+`"`)) {
			t.Fatalf("status %d body %s, want %d %s naming %s", resp.status, resp.body, status, code, field)
		}
	}

	// An absent block publishes exactly as before: no client_update member anywhere.
	resp := publish(liveOps, original, "")
	if resp.status != http.StatusCreated {
		t.Fatalf("publish without a block = %d (%s)", resp.status, resp.body)
	}
	var plain gateRelease
	decodeInto(t, resp.body, &plain)
	if hasMember(t, plain.Manifest, "client_update") || hasMember(t, plain.ServerManifest, "client_update") || string(plain.ClientUpdate) != "null" {
		t.Fatalf("a release without a block carries one: %s", resp.body)
	}

	// A bad block, and a min_client_version that disagrees with it, name their fields (R9, R10).
	bad := strings.Replace(gateBlock("1.4.0", "x"), "https://downloads", "http://downloads", 1)
	wantError(publish(admin, plain.ReleaseID, `,"client_update":`+bad), http.StatusBadRequest, "invalid_client_update", "client_update.action.url")
	disagree := strings.Replace(gateBlock("1.4.0", "x"), `"default":"1.4.0"`, `"default":"1.3.0"`, 1)
	wantError(publish(admin, plain.ReleaseID, `,"client_update":`+disagree), http.StatusBadRequest, "invalid_client_update", "min_client_version")

	// Setting minimums is admin (R14); an admin raising them needs a preview.
	block := gateBlock("1.4.1", "Update to keep playing.")
	wantError(publish(liveOps, plain.ReleaseID, `,"client_update":`+block), http.StatusForbidden, "insufficient_role", "client_update.min_version")
	wantError(publish(admin, plain.ReleaseID, `,"client_update":`+block), http.StatusUnprocessableEntity, "preview_required", "preview_id")

	// The preview renders what an outdated windows client receives, and allows a current one.
	previewPath := "/api/admin/config/channels/dev/client_update/preview"
	preview := func(version string) (int, map[string]any) {
		body := fmt.Sprintf(`{"base_release_id":%d,"client_update":%s,"client":{"platform":"windows","version":%q}}`,
			plain.ReleaseID, block, version)
		r := h.doJSON(t, http.MethodPost, previewPath, viewer, body)
		var out map[string]any
		decodeInto(t, r.body, &out)
		return r.status, out
	}
	status, blocked := preview("1.4.0")
	if status != http.StatusOK || blocked["decision"] != "block" || blocked["status"] != float64(426) {
		t.Fatalf("preview of 1.4.0 on windows = %d %v, want block 426", status, blocked)
	}
	details := blocked["body"].(map[string]any)["error"].(map[string]any)["details"].(map[string]any)
	if details["minimum"] != "1.4.1" || details["reason"] != "below_minimum" || details["release_id"] != float64(plain.ReleaseID) {
		t.Fatalf("preview details = %v", details)
	}
	if _, current := preview("1.4.1"); current["decision"] != "allow" || current["body"] != nil {
		t.Fatalf("preview of a current client = %v", current)
	}
	previewID, _ := blocked["preview_id"].(string)

	// With the preview's id the admin publish lands; the block is in the client manifest
	// only, and in the response and the history.
	resp = publish(admin, plain.ReleaseID, `,"client_update":`+block+`,"preview_id":"`+previewID+`"`)
	if resp.status != http.StatusCreated {
		t.Fatalf("admin publish with preview = %d (%s)", resp.status, resp.body)
	}
	var gated gateRelease
	decodeInto(t, resp.body, &gated)
	if !hasMember(t, gated.Manifest, "client_update") || hasMember(t, gated.ServerManifest, "client_update") ||
		!strings.Contains(string(gated.ClientUpdate), `"windows":"1.4.1"`) {
		t.Fatalf("gated release = %s", resp.body)
	}
	history := h.doJSON(t, http.MethodGet, releases+"?limit=1", viewer, "")
	if !strings.Contains(history.body, `"windows":"1.4.1"`) {
		t.Fatalf("history does not carry the block: %s", history.body)
	}

	// live_ops fixes the wording through the gate-only republish (R14): same versions,
	// new message, audited as release.client_update. Changing a minimum there is still 403.
	const republishPath = "/api/admin/config/channels/dev/client_update"
	reworded := gateBlock("1.4.1", "Please update from the launcher.")
	resp = h.doJSON(t, http.MethodPost, republishPath, liveOps,
		fmt.Sprintf(`{"base_release_id":%d,"client_update":%s}`, gated.ReleaseID, reworded))
	if resp.status != http.StatusCreated {
		t.Fatalf("live_ops reword = %d (%s)", resp.status, resp.body)
	}
	var reword gateRelease
	decodeInto(t, resp.body, &reword)
	if !strings.Contains(string(reword.ClientUpdate), "from the launcher") || !strings.Contains(string(reword.Manifest), name) {
		t.Fatalf("republish lost the block or the head's content: %s", resp.body)
	}
	var action string
	if err := db.Pool.QueryRow(t.Context(),
		`SELECT action FROM audit_log WHERE target = 'dev' ORDER BY id DESC LIMIT 1`).Scan(&action); err != nil || action != "release.client_update" {
		t.Fatalf("last audit action = %q, %v", action, err)
	}
	wantError(h.doJSON(t, http.MethodPost, republishPath, liveOps,
		fmt.Sprintf(`{"base_release_id":%d,"client_update":%s}`, reword.ReleaseID, gateBlock("1.4.0", "x"))),
		http.StatusForbidden, "insufficient_role", "client_update.min_version")

	// Lowering a minimum is admin but needs no preview, so an incident is never slowed.
	resp = h.doJSON(t, http.MethodPost, republishPath, admin,
		fmt.Sprintf(`{"base_release_id":%d,"client_update":%s}`, reword.ReleaseID, gateBlock("1.4.0", "Back to normal.")))
	if resp.status != http.StatusCreated {
		t.Fatalf("admin lowering without a preview = %d (%s)", resp.status, resp.body)
	}
}
