package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
)

func field(m map[string]any, path ...string) any {
	var v any = m
	for _, p := range path {
		obj, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = obj[p]
	}
	return v
}

// TestUpdatePreviewIsTheEnforcersDecision is why kind update is ops's (#197 left it in
// Config): the release alone lets 1.4.2 on windows through, and an enforcer does not,
// because the operator's gate for windows asks 1.5.0 (OG-9). Config's preview reads the
// release alone; this one reads the snapshot the enforcers hold.
func TestUpdatePreviewIsTheEnforcersDecision(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)

	var cu clientgate.ClientUpdate
	if err := json.Unmarshal(f.built.Snapshot.Update.Channels["live"].ClientUpdate, &cu); err != nil {
		t.Fatal(err)
	}
	release := &clientgate.Policy{Channel: "live", ReleaseID: 42, MinClientVersion: "1.4.0", ClientUpdate: &cu}
	if d := clientgate.Decide(release, clientgate.Facts{Version: "1.4.2", Platform: "windows"}); d.Blocked() {
		t.Fatalf("the release alone blocks 1.4.2: %+v", d)
	}

	w, p := f.call(t, http.MethodPost, api.PreviewPath,
		`{"kind":"update","platform":"windows","client_version":"1.4.2","launcher":"custom"}`, servicekey.RoleViewer)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if p["decision"] != "block" || p["reason"] != "client_outdated" || p["status"] != float64(426) || p["channel"] != "live" ||
		p["class"] != "session.boot" || p["snapshot_revision"] != float64(812) {
		t.Fatalf("got %s", w.Body.String())
	}
	if field(p, "body", "error", "code") != "client_outdated" || field(p, "body", "error", "details", "minimum") != "1.5.0" ||
		field(p, "body", "error", "details", "client_update", "action", "url") != "https://store.example.com/game" {
		t.Fatalf("426 body %s", w.Body.String())
	}
	if p["preview_id"] != clientgate.PreviewID(&cu, "1.4.0", 42) {
		t.Errorf("preview_id %v is not the served release's", p["preview_id"])
	}

	// android has no operator gate, so the release's minimum decides it.
	w, p = f.call(t, http.MethodPost, api.PreviewPath, `{"kind":"update","platform":"android","client_version":"1.4.2"}`, servicekey.RoleViewer)
	if p["decision"] != "allow" || p["status"] != float64(200) || p["result"] != "current" {
		t.Fatalf("android %d %s", w.Code, w.Body.String())
	}
}

// TestUpdatePreviewOfACandidateMintsConfigsPreviewID: a block not yet published, against
// the release it would replace, is evaluated in the release's place, and its preview_id
// is the one Config's publish checks, so a raise previewed here can be published.
func TestUpdatePreviewOfACandidateMintsConfigsPreviewID(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	candidate := `{"latest_version":"1.6.0","min_version":{"default":"1.6.0"},"launcher":"custom",
		"action":{"type":"url","url":"https://downloads.example.com/game"},"message":{"default":"1.6.0 is out."},
		"support_url":null,"store_links":{},"steam_appid":null}`
	w, p := f.call(t, http.MethodPost, api.PreviewPath, `{"kind":"update","platform":"android","client_version":"1.5.0",
		"base_release_id":42,"client_update":`+candidate+`}`, servicekey.RoleViewer)
	if w.Code != http.StatusOK || p["decision"] != "block" || field(p, "body", "error", "details", "minimum") != "1.6.0" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	cu, fe := clientgate.Validate(json.RawMessage(candidate))
	if fe != nil {
		t.Fatal(fe)
	}
	if want := clientgate.PreviewID(cu, "1.6.0", 42); p["preview_id"] != want {
		t.Errorf("preview_id %v, want %s", p["preview_id"], want)
	}
}

// TestUpdatePreviewInAHardWindowIsMaintenance is R32 through the preview: a hard window
// outranks the update gate, and the answer is the 503 an enforcer sends.
func TestUpdatePreviewInAHardWindowIsMaintenance(t *testing.T) {
	s := servedSnapshot()
	hardWindow(&s)
	f := newOpsFixture(t, s, opsNow)
	w, p := f.call(t, http.MethodPost, api.PreviewPath, `{"kind":"update","at":"2026-10-21T09:05:00Z",
		"platform":"windows","client_version":"1.0.0","locale":"en"}`, servicekey.RoleViewer)
	if p["decision"] != "block" || p["reason"] != "maintenance" || p["status"] != float64(503) || p["retry_after"] != float64(60) ||
		field(p, "body", "error", "details", "notice_id") != "ntc_20261021_db" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestUpdatePreviewRefusals(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	for name, c := range map[string]struct {
		body, code, field string
	}{
		"unknown channel":                {`{"kind":"update","channel":"beta"}`, "validation_failed", "channel"},
		"a candidate with no base":       {`{"kind":"update","min_client_version":"1.6.0"}`, "validation_failed", "base_release_id"},
		"a minimum that is not semver":   {`{"kind":"update","base_release_id":42,"min_client_version":"1.6"}`, "validation_failed", "min_client_version"},
		"a block that does not validate": {`{"kind":"update","base_release_id":42,"client_update":{"latest_version":"x"}}`, "invalid_client_update", ""},
	} {
		w, p := f.call(t, http.MethodPost, api.PreviewPath, c.body, servicekey.RoleViewer)
		if w.Code != http.StatusBadRequest || field(p, "error", "code") != c.code ||
			(c.field != "" && field(p, "error", "details", "field") != c.field) {
			t.Errorf("%s = %d %s", name, w.Code, w.Body.String())
		}
	}
	f.built = nil
	if w, _ := f.call(t, http.MethodPost, api.PreviewPath, `{"kind":"update"}`, servicekey.RoleViewer); w.Code != http.StatusServiceUnavailable {
		t.Errorf("before the first build = %d, want 503", w.Code)
	}
}
