package server

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/telemetry/internal/testdb"
)

// TestEndToEnd drives the real handlers over the real store: a client's batch and crash reports in, the
// staff API's view out, including the regression rule and the log download. It needs Postgres and skips
// without TELEMETRY_TEST_DATABASE_URL.
func TestEndToEnd(t *testing.T) {
	db, ctx := testdb.Open(t)
	if err := db.EnsurePartitions(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	g := newRig(t, rigOpts{store: db, schema: eventSchema})

	// Sessions and events.
	if w := g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(batchBody), nil); w.Code != 202 {
		t.Fatalf("batch: %d %s", w.Code, w.Body)
	}
	end := `{"v":1,"session_id":"` + sessionID + `","events":[{"kind":"session_end","length_s":600,"frame_ms":{"p50":7,"p95":12,"p99":30},"hitch_count":2}]}`
	if w := g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(end), nil); w.Code != 202 {
		t.Fatalf("end: %d %s", w.Code, w.Body)
	}
	w := g.do("GET", "/api/admin/telemetry/overview?days=7", g.staff("viewer"), "", nil, nil)
	var ov struct {
		Rows []struct {
			ClientVersion string `json:"client_version"`
			OS            string `json:"os"`
			GPUVendor     string `json:"gpu_vendor"`
			Sessions      int    `json:"sessions"`
			SessionsEnded int    `json:"sessions_ended"`
			LengthSSum    int    `json:"length_s_sum"`
		}
	}
	_ = json.Unmarshal(w.Body.Bytes(), &ov)
	if w.Code != 200 || len(ov.Rows) != 1 || ov.Rows[0].Sessions != 1 || ov.Rows[0].SessionsEnded != 1 || ov.Rows[0].LengthSSum != 600 || ov.Rows[0].GPUVendor != "nvidia" {
		t.Fatalf("overview: %d %s", w.Code, w.Body)
	}
	w = g.do("GET", "/api/admin/telemetry/events?days=7", g.staff("viewer"), "", nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"level_complete"`) || strings.Contains(w.Body.String(), "unlisted") {
		t.Fatalf("events: %d %s", w.Code, w.Body)
	}

	// A crash with a log.
	post := func(version string) string {
		rep := strings.Replace(crashReport(), `"client_version":"1.4.2"`, `"client_version":"`+version+`"`, 1)
		body, ct := multipartBody(t, [][2]string{{"report", rep}, {"log", "line\nbob@example.com\n"}})
		w := g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, nil)
		if w.Code != 202 {
			t.Fatalf("crash %s: %d %s", version, w.Code, w.Body)
		}
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out.ID
	}
	eventID := post("1.4.2")
	post("1.4.2")

	w = g.do("GET", "/api/admin/telemetry/crashes?status=open", g.staff("viewer"), "", nil, nil)
	var list struct {
		Groups []struct {
			ID    string `json:"id"`
			Count int    `json:"count"`
			Type  string `json:"type"`
		}
		Total int
	}
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if len(list.Groups) != 1 || list.Groups[0].Count != 2 || list.Total != 1 {
		t.Fatalf("list: %s", w.Body)
	}
	gid := list.Groups[0].ID

	w = g.do("GET", "/api/admin/telemetry/crashes/"+gid, g.staff("viewer"), "", nil, nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "bob") || !strings.Contains(w.Body.String(), `"text_encoding":"plain"`) {
		t.Fatalf("detail: %d %s", w.Code, w.Body)
	}
	w = g.do("GET", "/api/admin/telemetry/crashes/"+gid+"/events/"+eventID+"/log", g.staff("viewer"), "", nil, nil)
	body, _ := io.ReadAll(w.Body)
	if w.Code != 200 || strings.Contains(string(body), "bob") || !strings.Contains(string(body), "<email>") {
		t.Fatalf("log: %d %q", w.Code, body)
	}

	// Resolve with a fix version; an older client leaves it resolved; the fix version reopens it.
	act := func(path, role, payload string) *httptest.ResponseRecorder {
		var rd io.Reader
		if payload != "" {
			rd = strings.NewReader(payload)
		}
		return g.do("POST", "/api/admin/telemetry/crashes/"+gid+"/"+path, g.staff(role), "", rd, nil)
	}
	if w := act("resolve", "live_ops", `{"fixed_in":"1.4.3"}`); w.Code != 200 {
		t.Fatalf("resolve: %d %s", w.Code, w.Body)
	}
	post("1.4.2")
	if status(t, g, gid) != "resolved" {
		t.Error("an older client reopened a resolved group")
	}
	post("1.4.3")
	if status(t, g, gid) != "open" {
		t.Error("the fix version did not reopen the group")
	}
	w = g.do("GET", "/api/admin/telemetry/crashes?status=regressed", g.staff("viewer"), "", nil, nil)
	if !strings.Contains(w.Body.String(), gid) {
		t.Errorf("the regression is not listed: %s", w.Body)
	}
	if w := act("ignore", "live_ops", ""); w.Code != 200 || status(t, g, gid) != "ignored" {
		t.Errorf("ignore: %d", w.Code)
	}
	post("9.0.0")
	if status(t, g, gid) != "ignored" {
		t.Error("an ignored group was reopened by a report")
	}
	if w := act("reopen", "live_ops", ""); w.Code != 200 || status(t, g, gid) != "open" {
		t.Errorf("reopen: %d", w.Code)
	}
}

func status(t *testing.T, g *rig, gid string) string {
	t.Helper()
	w := g.do("GET", "/api/admin/telemetry/crashes/"+gid, g.staff("viewer"), "", nil, nil)
	var d struct {
		Group struct{ Status string }
	}
	_ = json.Unmarshal(w.Body.Bytes(), &d)
	return d.Group.Status
}
