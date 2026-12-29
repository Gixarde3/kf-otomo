package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// The 02-ops-gates rules the maintenance writes add to the owner's maintenance API: If-Match and
// stale_revision (R48), the window and class checks (R20, R21, R23), the admin bar for
// a write-class exemption, the preview and its preview_id (R52, §14), and the notice id
// (R49). The store is the same fake as maintenance_test.go.

var gateNow = time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)

const hardWindowBody = `{"mode":"hard","starts_at":"2026-10-21T09:00:00Z","ends_at":"2026-10-21T09:30:00Z",
	"warn_lead_seconds":600,"title":{"en":"Scheduled maintenance"},"message":{"en":"Back at 09:30 UTC."}`

// gateFixture is the owner's fixture with a fixed clock, the preview handler, and
// OPS_ADMIN_REQUIRE_PRECONDITIONS as given.
func gateFixture(t *testing.T, require bool) (*maintenanceFixture, http.HandlerFunc) {
	t.Helper()
	f := newMaintenanceFixture(t)
	deps := api.MaintenanceDeps{
		Keys:                 mustKeys(t, f.keys),
		Store:                f.store,
		Rebuilt:              func(context.Context) error { f.rebuilt++; return nil },
		Now:                  func() time.Time { return gateNow },
		RequirePreconditions: require,
	}
	f.get, f.put = api.MaintenanceGet(deps), api.MaintenancePut(deps)
	return f, api.MaintenancePreview(deps)
}

func errorBody(t *testing.T, w *httptest.ResponseRecorder) (code, field string, current int64) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Field           string `json:"field"`
				CurrentRevision int64  `json:"current_revision"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, w.Body.String())
	}
	return body.Error.Code, body.Error.Details.Field, body.Error.Details.CurrentRevision
}

type previewBody struct {
	EffectiveMode    string `json:"effective_mode"`
	SnapshotRevision int64  `json:"snapshot_revision"`
	Decision         string `json:"decision"`
	Rule             string `json:"rule"`
	Status           int    `json:"status"`
	RetryAfter       int    `json:"retry_after"`
	Body             *struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details struct {
				NoticeID         string `json:"notice_id"`
				SnapshotRevision int64  `json:"snapshot_revision"`
			} `json:"details"`
		} `json:"error"`
	} `json:"body"`
	Classes []struct {
		Class    string   `json:"class"`
		Bound    []string `json:"bound"`
		Decision string   `json:"decision"`
	} `json:"classes"`
	PreviewID string `json:"preview_id"`
}

func preview(t *testing.T, f *maintenanceFixture, h http.HandlerFunc, body, role string) (*httptest.ResponseRecorder, previewBody) {
	t.Helper()
	w := f.do(t, h, http.MethodPost, body, role, nil)
	var p previewBody
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
			t.Fatalf("preview body is not JSON: %v", err)
		}
	}
	return w, p
}

// R48: If-Match is the record's revision. It is passed to the store, whose stale answer
// is 409 stale_revision with the current revision. Absent, it is 428 only when required.
func TestMaintenanceIfMatch(t *testing.T) {
	f, _ := gateFixture(t, false)
	open := `{"mode":"off","message":{}}`

	w := f.do(t, f.put, http.MethodPut, open, "live_ops", map[string]string{"If-Match": `"7"`})
	if w.Code != http.StatusOK || f.store.written[0].IfRevision == nil || *f.store.written[0].IfRevision != 7 {
		t.Fatalf("If-Match \"7\" = %d %s, want 200 with IfRevision 7 passed to the store", w.Code, w.Body.String())
	}
	if w = f.do(t, f.put, http.MethodPut, open, "live_ops", nil); w.Code != http.StatusOK || f.store.written[1].IfRevision != nil {
		t.Fatalf("no If-Match while not required = %d, want 200 with no revision check", w.Code)
	}

	w = f.do(t, f.put, http.MethodPut, open, "live_ops", map[string]string{"If-Match": "seven"})
	if code, field, _ := errorBody(t, w); w.Code != http.StatusBadRequest || code != "validation_failed" || field != "If-Match" {
		t.Errorf("malformed If-Match = %d %s, want 400 on If-Match", w.Code, w.Body.String())
	}

	f.store.writeErr = &store.StaleRevisionError{Current: 9}
	w = f.do(t, f.put, http.MethodPut, open, "live_ops", map[string]string{"If-Match": `W/"7"`})
	if code, _, current := errorBody(t, w); w.Code != http.StatusConflict || code != "stale_revision" || current != 9 {
		t.Errorf("stale write = %d %s, want 409 stale_revision with current_revision 9", w.Code, w.Body.String())
	}

	required, _ := gateFixture(t, true)
	w = required.do(t, required.put, http.MethodPut, open, "live_ops", nil)
	if code, _, _ := errorBody(t, w); w.Code != http.StatusPreconditionRequired || code != "precondition_required" {
		t.Errorf("no If-Match while required = %d %s, want 428", w.Code, w.Body.String())
	}
	if len(required.store.written) != 0 {
		t.Error("a write without If-Match reached the store while required")
	}
}

// R20, R21 and R23 join the owner's validation as more problems in the same 400.
func TestMaintenanceWindowAndClassRules(t *testing.T) {
	f, _ := gateFixture(t, false)
	for name, c := range map[string]struct{ body, want string }{
		"sub-minute start": {strings.Replace(hardWindowBody, "09:00:00Z", "09:00:30Z", 1) + `}`, "whole minute"},
		"over 24 hours":    {strings.Replace(hardWindowBody, "2026-10-21T09:30", "2026-10-22T10:00", 1) + `}`, "24 hours"},
		"in the past":      {strings.ReplaceAll(hardWindowBody, "2026-10-21", "2026-10-20") + `}`, "past"},
		"unknown class":    {hardWindowBody + `,"exempt_classes":["shop.buy"]}`, "not a route class"},
		"never gated":      {hardWindowBody + `,"exempt_classes":["admin.write"]}`, "never gated"},
	} {
		w := f.do(t, f.put, http.MethodPut, c.body, "admin", nil)
		if code, _, _ := errorBody(t, w); w.Code != http.StatusBadRequest || code != "validation_failed" || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s = %d %s, want 400 naming %q", name, w.Code, w.Body.String(), c.want)
		}
	}
	if len(f.store.written) != 0 {
		t.Errorf("an invalid record reached the store: %+v", f.store.written)
	}
	// The console's default exemptions still save (R23 as relaxed for it).
	if w := f.do(t, f.put, http.MethodPut, hardWindowBody+`,"exempt_classes":["patch.read","auth.refresh"]}`, "live_ops", nil); w.Code != http.StatusOK {
		t.Errorf("the console's default exemptions = %d %s, want 200", w.Code, w.Body.String())
	}
}

// 06-admin-webui §6: exempting a write class needs the admin key; a read class does not.
func TestExemptingAWriteClassNeedsAdmin(t *testing.T) {
	f, _ := gateFixture(t, false)
	writeExempt := hardWindowBody + `,"exempt_classes":["session.write"]}`

	w := f.do(t, f.put, http.MethodPut, writeExempt, "live_ops", nil)
	if code, field, _ := errorBody(t, w); w.Code != http.StatusForbidden || code != "forbidden" || field != "exempt_classes" {
		t.Fatalf("live_ops exempting session.write = %d %s, want 403 on exempt_classes", w.Code, w.Body.String())
	}
	if len(f.store.written) != 0 {
		t.Fatal("a refused exemption reached the store")
	}
	if w = f.do(t, f.put, http.MethodPut, hardWindowBody+`,"exempt_classes":["session.read"]}`, "live_ops", nil); w.Code != http.StatusOK {
		t.Errorf("live_ops exempting session.read = %d %s, want 200", w.Code, w.Body.String())
	}
	if w = f.do(t, f.put, http.MethodPut, writeExempt, "admin", nil); w.Code != http.StatusOK {
		t.Errorf("admin exempting session.write = %d %s, want 200", w.Code, w.Body.String())
	}
	// Keeping an exemption admin already granted is not adding one.
	if w = f.do(t, f.put, http.MethodPut, writeExempt, "live_ops", nil); w.Code != http.StatusOK {
		t.Errorf("live_ops keeping an existing exemption = %d %s, want 200", w.Code, w.Body.String())
	}
}

// §14 and R52: the preview answers the decision, rule and 503 body for a class, the
// decision for every class, and a preview_id; a PUT that sends it must match it, and
// with preconditions required a write that closes more must send it.
func TestPreviewAndPreviewID(t *testing.T) {
	f, h := gateFixture(t, true)
	candidate := `{"kind":"maintenance","at":"2026-10-21T09:05:00Z","class":"session.write","maintenance":` + hardWindowBody + `}}`

	w, p := preview(t, f, h, candidate, "viewer")
	if w.Code != http.StatusOK {
		t.Fatalf("viewer preview = %d %s, want 200", w.Code, w.Body.String())
	}
	if p.EffectiveMode != "hard" || p.Decision != "block" || p.Rule != "hard_maintenance" || p.Status != 503 || p.RetryAfter != 60 {
		t.Errorf("preview of session.write inside the window = %+v", p)
	}
	if p.Body == nil || p.Body.Error.Code != "maintenance" || p.Body.Error.Message != "Back at 09:30 UTC." || p.Body.Error.Details.SnapshotRevision != 7 ||
		!regexp.MustCompile(`^ntc_20261021_[0-9a-f]{6}$`).MatchString(p.Body.Error.Details.NoticeID) {
		t.Errorf("preview 503 body = %+v", p.Body)
	}
	if len(p.Classes) == 0 || p.PreviewID == "" {
		t.Fatalf("preview has no class list or preview_id: %s", w.Body.String())
	}
	for _, c := range p.Classes {
		if c.Class == "patch.read" && (c.Decision != "allow" || len(c.Bound) == 0) {
			t.Errorf("patch.read in the class list = %+v, want allow with its routes", c)
		}
	}
	if len(f.store.written) != 0 || f.rebuilt != 0 {
		t.Fatal("a preview wrote")
	}

	ifMatch := map[string]string{"If-Match": `"7"`}
	if w = f.do(t, f.put, http.MethodPut, hardWindowBody+`}`, "live_ops", ifMatch); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("closing more without a preview_id = %d %s, want 422", w.Code, w.Body.String())
	}
	other := hardWindowBody + `,"block_login":true,"preview_id":"` + p.PreviewID + `"}`
	if w = f.do(t, f.put, http.MethodPut, other, "live_ops", ifMatch); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("a preview_id of a different record = %d %s, want 422", w.Code, w.Body.String())
	}
	if code, field, _ := errorBody(t, w); code != "preview_required" || field != "preview_id" {
		t.Errorf("422 body = %s, want preview_required on preview_id", w.Body.String())
	}
	if len(f.store.written) != 0 {
		t.Fatal("a write without a matching preview reached the store")
	}
	w = f.do(t, f.put, http.MethodPut, hardWindowBody+`,"preview_id":"`+p.PreviewID+`"}`, "live_ops", ifMatch)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT with the preview's id = %d %s, want 200", w.Code, w.Body.String())
	}
	// Loosening needs no preview.
	if w = f.do(t, f.put, http.MethodPut, `{"mode":"off","message":{}}`, "live_ops", map[string]string{"If-Match": `"8"`}); w.Code != http.StatusOK {
		t.Errorf("opening up without a preview = %d %s, want 200", w.Code, w.Body.String())
	}
}

func TestPreviewRefusals(t *testing.T) {
	f, h := gateFixture(t, false)
	if w, _ := preview(t, f, h, `{"kind":"maintenance"}`, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("preview without a key = %d, want 401", w.Code)
	}
	for name, c := range map[string]struct{ body, field string }{
		"unknown kind":  {`{"kind":"shop"}`, "kind"},
		"unknown class": {`{"kind":"maintenance","class":"shop.buy"}`, "class"},
		"bad at":        {`{"kind":"maintenance","at":"tomorrow"}`, "at"},
	} {
		w, _ := preview(t, f, h, c.body, "viewer")
		if code, field, _ := errorBody(t, w); w.Code != http.StatusBadRequest || code != "validation_failed" || field != c.field {
			t.Errorf("%s = %d %s, want 400 on %s", name, w.Code, w.Body.String(), c.field)
		}
	}
	// Without a candidate the stored record is previewed: off allows everything.
	w, p := preview(t, f, h, `{"kind":"maintenance","class":"economy.write"}`, "viewer")
	if w.Code != http.StatusOK || p.EffectiveMode != "off" || p.Decision != "allow" || p.Status != 200 || p.Body != nil {
		t.Errorf("preview of the stored off record = %d %s", w.Code, w.Body.String())
	}
}

// R49: a new window gets a minted id, a named id is kept, and an off record has none.
func TestMaintenanceWriteSetsTheNoticeID(t *testing.T) {
	f, _ := gateFixture(t, false)
	if w := f.do(t, f.put, http.MethodPut, hardWindowBody+`}`, "live_ops", nil); w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", w.Code, w.Body.String())
	}
	if id := f.store.written[0].NoticeID; !regexp.MustCompile(`^ntc_20261021_[0-9a-f]{6}$`).MatchString(id) {
		t.Errorf("minted notice id = %q", id)
	}
	if w := f.do(t, f.put, http.MethodPut, hardWindowBody+`,"notice_id":"ntc_20261021_abc123"}`, "live_ops", nil); w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", w.Code, w.Body.String())
	}
	if id := f.store.written[1].NoticeID; id != "ntc_20261021_abc123" {
		t.Errorf("named notice id = %q, want it kept", id)
	}
	if w := f.do(t, f.put, http.MethodPut, `{"mode":"off","message":{}}`, "live_ops", nil); w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", w.Code, w.Body.String())
	}
	if id := f.store.written[2].NoticeID; id != "" {
		t.Errorf("an off record carries notice id %q", id)
	}
}
