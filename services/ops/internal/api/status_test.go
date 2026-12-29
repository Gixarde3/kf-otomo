package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// TestStatusIsWhatTheEnforcersHold: in a hard window's lead, the status says warning until
// 09:00, read from the served snapshot, so the browser never computes a mode (06-admin-webui
// §7.2). Each cached channel carries its release and age.
func TestStatusIsWhatTheEnforcersHold(t *testing.T) {
	s := servedSnapshot()
	hardWindow(&s)
	f := newOpsFixture(t, s, time.Date(2026, 10, 21, 8, 55, 0, 0, time.UTC))
	w, p := f.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if field(p, "maintenance", "mode") != "hard" || field(p, "maintenance", "effective_mode") != "warning" ||
		field(p, "maintenance", "effective_until") != "2026-10-21T09:00:00Z" || field(p, "maintenance", "notice_id") != "ntc_20261021_db" ||
		field(p, "snapshot", "revision") != float64(812) || field(p, "snapshot", "age_seconds") != float64(3) {
		t.Fatalf("got %s", w.Body.String())
	}
	update := p["update"].([]any)
	if len(update) != 1 || field(update[0].(map[string]any), "release_id") != float64(42) ||
		field(update[0].(map[string]any), "age_seconds") != float64(3330) {
		t.Fatalf("update %v", update)
	}
}

func TestUpdateRoutesServeTheCacheAndTheGates(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	w, p := f.call(t, http.MethodGet, api.UpdatePath, "", servicekey.RoleViewer)
	if w.Code != http.StatusOK || len(p["gates"].([]any)) != 1 ||
		field(p["channels"].([]any)[0].(map[string]any), "client_update", "latest_version") != "1.4.2" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	w, p = f.call(t, http.MethodGet, "/api/admin/ops/update/live", "", servicekey.RoleViewer)
	if w.Code != http.StatusOK || field(p, "cached", "release_id") != float64(42) || len(p["gates"].([]any)) != 1 {
		t.Fatalf("live %d %s", w.Code, w.Body.String())
	}
	// A channel with nothing cached has no gate (decision G6): cached is null.
	w, p = f.call(t, http.MethodGet, "/api/admin/ops/update/dev", "", servicekey.RoleViewer)
	if w.Code != http.StatusOK || p["cached"] != nil || len(p["gates"].([]any)) != 0 {
		t.Fatalf("dev %d %s", w.Code, w.Body.String())
	}
	if w, _ := f.call(t, http.MethodGet, "/api/admin/ops/update/beta", "", servicekey.RoleViewer); w.Code != http.StatusNotFound {
		t.Errorf("an unknown channel = %d, want 404", w.Code)
	}
}

// TestClassesAreTheRegistryWithTodaysDecision: every class, whether a window may list it
// and whether listing it needs admin, and what the served snapshot gives it now.
func TestClassesAreTheRegistryWithTodaysDecision(t *testing.T) {
	s := servedSnapshot()
	hardWindow(&s, "session.read")
	f := newOpsFixture(t, s, time.Date(2026, 10, 21, 9, 5, 0, 0, time.UTC))
	w, p := f.call(t, http.MethodGet, api.ClassesPath, "", servicekey.RoleViewer)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	got := map[string]map[string]any{}
	for _, c := range p["classes"].([]any) {
		got[c.(map[string]any)["class"].(string)] = c.(map[string]any)
	}
	if len(got) != 15 {
		t.Fatalf("%d classes", len(got))
	}
	for class, want := range map[string]struct {
		decision          string
		exemptible, admin bool
	}{
		"patch.read":    {"allow", false, false},
		"session.read":  {"warn", true, false},
		"session.write": {"block", true, true},
		"economy.write": {"block", true, true},
		"admin.write":   {"allow", false, false},
	} {
		c := got[class]
		if c["decision"] != want.decision || c["exemptible"] != want.exemptible || c["exempt_needs_admin"] != want.admin {
			t.Errorf("%s: %v", class, c)
		}
	}
}

func TestAuditPagesAndValidates(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	for i := int64(5); i >= 1; i-- {
		action := store.AuditAction
		if i == 3 {
			action = store.UpdateGateAuditAction
		}
		f.audit.rows = append(f.audit.rows, store.AuditRow{ID: i, At: opsNow, ActorID: "staff-1", ActorName: "Ada",
			Action: action, Reason: "r", Before: json.RawMessage(`{}`), After: json.RawMessage(`{}`)})
	}
	w, p := f.call(t, http.MethodGet, api.AuditPath+"?limit=2", "", servicekey.RoleViewer)
	if w.Code != http.StatusOK || len(p["items"].([]any)) != 2 || p["next_before"] != float64(4) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	w, p = f.call(t, http.MethodGet, api.AuditPath+"?before=4&action=update_gate.update", "", servicekey.RoleViewer)
	if w.Code != http.StatusOK || len(p["items"].([]any)) != 1 || p["next_before"] != nil || f.audit.last.Limit != api.DefaultAuditLimit {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	for query, name := range map[string]string{"limit=0": "limit", "limit=201": "limit", "before=x": "before", "action=delete": "action"} {
		w, p := f.call(t, http.MethodGet, api.AuditPath+"?"+query, "", servicekey.RoleViewer)
		if w.Code != http.StatusBadRequest || field(p, "error", "details", "field") != name {
			t.Errorf("%s = %d %s", query, w.Code, w.Body.String())
		}
	}
}

func TestReadRoutesBeforeTheFirstBuildAre503(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	f.built = nil
	for _, path := range []string{api.StatusPath, api.UpdatePath, "/api/admin/ops/update/live", api.ClassesPath} {
		if w, _ := f.call(t, http.MethodGet, path, "", servicekey.RoleViewer); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s = %d, want 503", path, w.Code)
		}
	}
}

// TestMaintenanceGaugesFollowTheClock is §18's ops_maintenance_mode and
// ops_maintenance_window_active: the effective mode at scrape time, so a scheduled window
// shows when it opens and not when it is written.
func TestMaintenanceGaugesFollowTheClock(t *testing.T) {
	s := servedSnapshot()
	hardWindow(&s)
	built := snapshot.Built{Snapshot: s, BuiltAt: opsNow}
	now := opsNow
	reg := prometheus.NewRegistry()
	reg.MustRegister(api.MaintenanceGauges(func() (snapshot.Built, bool) { return built, true }, func() time.Time { return now })...)
	for _, c := range []struct {
		at           time.Time
		mode, active string
	}{
		{opsNow, "off", "0"},
		{time.Date(2026, 10, 21, 8, 55, 0, 0, time.UTC), "warning", "1"},
		{time.Date(2026, 10, 21, 9, 5, 0, 0, time.UTC), "hard", "1"},
	} {
		now = c.at
		want := `
# HELP ops_maintenance_mode 1 for the effective maintenance mode, 0 for the others.
# TYPE ops_maintenance_mode gauge
ops_maintenance_mode{mode="hard"} ` + map[bool]string{true: "1", false: "0"}[c.mode == "hard"] + `
ops_maintenance_mode{mode="off"} ` + map[bool]string{true: "1", false: "0"}[c.mode == "off"] + `
ops_maintenance_mode{mode="warning"} ` + map[bool]string{true: "1", false: "0"}[c.mode == "warning"] + `
# HELP ops_maintenance_window_active 1 while the effective maintenance mode is warning or hard, else 0.
# TYPE ops_maintenance_window_active gauge
ops_maintenance_window_active ` + c.active + "\n"
		if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "ops_maintenance_mode", "ops_maintenance_window_active"); err != nil {
			t.Errorf("at %s: %v", c.at.Format(time.TimeOnly), err)
		}
	}
}

// TestAdminWritesAreCountedByResult is ops_admin_writes_total{result}: a viewer's write is
// forbidden, a body that fails validation invalid, and every series exists at zero first.
func TestAdminWritesAreCountedByResult(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	if got := testutil.ToFloat64(counter(f.writes, "ok")); got != 0 {
		t.Fatalf("ok starts at %v", got)
	}
	f.call(t, http.MethodPut, api.MaintenancePath, `{"mode":"hard","reason":"x"}`, servicekey.RoleViewer)
	f.call(t, http.MethodPut, api.UpdateGatePath, `{"reason":"x"}`, servicekey.RoleLiveOps)
	f.call(t, http.MethodPut, api.UpdateGatePath, `{"gates":[],"reason":"clear the gates"}`, servicekey.RoleLiveOps)
	for result, want := range map[string]float64{"forbidden": 1, "invalid": 1, "ok": 1, "stale": 0} {
		if got := testutil.ToFloat64(counter(f.writes, result)); got != want {
			t.Errorf("%s = %v, want %v", result, got, want)
		}
	}
}

func counter(w *api.AdminWrites, result string) prometheus.Collector {
	return w.Collector().(*prometheus.CounterVec).WithLabelValues(result)
}

// enforcerRows indexes the status' enforcers[] by role/instance.
func enforcerRows(t *testing.T, p map[string]any) map[string]map[string]any {
	t.Helper()
	rows := map[string]map[string]any{}
	for _, e := range p["enforcers"].([]any) {
		m := e.(map[string]any)
		rows[m["role"].(string)+"/"+m["instance"].(string)] = m
	}
	return rows
}

// TestStatusSaysNotAppliedBeforeAnyEnforcerPolls: ops cannot claim what it has not seen.
func TestStatusSaysNotAppliedBeforeAnyEnforcerPolls(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	_, p := f.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if p["applied"] != false || p["applied_reason"] != "no_enforcers_seen" || len(p["enforcers"].([]any)) != 0 ||
		p["snapshot_revision"] != float64(812) || p["expected_apply_seconds"] != float64(65) {
		t.Fatalf("%v", p)
	}
}

// TestStatusAppliedFollowsTheRevisionsEnforcersHold: pending until every fresh enforcer
// holds the current revision, then applied; a stale straggler is listed but not counted.
func TestStatusAppliedFollowsTheRevisionsEnforcersHold(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	f.poll(t, servicekey.RoleGateway, "gw-1", 812)
	f.poll(t, servicekey.RoleGateway, "gw-2", 811) // has not picked 812 up yet
	f.poll(t, servicekey.RoleAuth, "", 0)          // first poll: holds nothing
	w, p := f.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if w.Code != http.StatusOK || p["applied"] != false || p["applied_reason"] != "enforcers_behind" {
		t.Fatalf("%d %v", w.Code, p)
	}
	rows := enforcerRows(t, p)
	if len(rows) != 3 || rows["gateway/gw-2"]["held_revision"] != float64(811) || rows["gateway/gw-1"]["held_revision"] != float64(812) ||
		rows["auth/"]["held_revision"] != float64(0) || rows["gateway/gw-1"]["last_seen"] != "2026-10-21T08:00:00Z" {
		t.Fatalf("%v", rows)
	}

	f.now = f.now.Add(5 * time.Second)
	f.poll(t, servicekey.RoleGateway, "gw-2", 812)
	f.poll(t, servicekey.RoleAuth, "", 812)
	f.poll(t, servicekey.RoleGateway, "gw-1", 812)
	_, p = f.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if p["applied"] != true || p["applied_reason"] != "applied" || enforcerRows(t, p)["gateway/gw-2"]["age_seconds"] != float64(0) {
		t.Fatalf("%v", p)
	}

	// A replica that went quiet for over 90 s no longer holds the answer back, but is
	// still listed so the console can warn about it.
	f.now = f.now.Add(2 * time.Minute)
	f.poll(t, servicekey.RoleGateway, "gw-1", 812)
	_, p = f.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if p["applied"] != true || len(p["enforcers"].([]any)) != 3 || enforcerRows(t, p)["auth/"]["age_seconds"] != float64(120) {
		t.Fatalf("%v", p)
	}

	// A new revision is pending again for everyone.
	f.built.Snapshot.Revision = 813
	_, p = f.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if p["applied"] != false || p["snapshot_revision"] != float64(813) {
		t.Fatalf("%v", p)
	}
}

// TestSnapshotPollsAreRecordedOnlyWhenAuthenticated: a refused key records nothing, and
// the 304 path records like the 200.
func TestSnapshotPollsAreRecordedOnlyWhenAuthenticated(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	r := httptest.NewRequest(http.MethodGet, api.SnapshotPath, nil)
	r.Header.Set("Authorization", "Bearer nope")
	r.Header.Set(enforcers.HeaderInstance, "intruder")
	f.mux.ServeHTTP(httptest.NewRecorder(), r)
	if w := f.poll(t, servicekey.RoleSession, "s-1", 812); w.Code != http.StatusNotModified {
		t.Fatalf("%d", w.Code)
	}
	if rows := enforcerRows(t, firstStatus(t, f)); len(rows) != 1 || rows["session/s-1"] == nil {
		t.Fatalf("%v", rows)
	}
}

func firstStatus(t *testing.T, f *opsFixture) map[string]any {
	t.Helper()
	_, p := f.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	return p
}

// TestExpectedApplyIsTwoRefreshesAndARebuild: an enforcer names the revision it holds only
// in the poll after the one that fetched it, so the worst case is the rebuild plus two
// refreshes, and the default matches the default refresh.
func TestExpectedApplyIsTwoRefreshesAndARebuild(t *testing.T) {
	if api.DefaultExpectedApply != 65*time.Second {
		t.Errorf("DefaultExpectedApply = %v", api.DefaultExpectedApply)
	}
	if got := api.ExpectedApply(30 * time.Second); got != 65*time.Second {
		t.Errorf("ExpectedApply(30s) = %v, want 65s", got)
	}
	if got := api.ExpectedApply(10 * time.Second); got != 25*time.Second {
		t.Errorf("ExpectedApply(10s) = %v, want 25s", got)
	}
}

// TestAuditFeedIsTheMergedShape: the feed the Dashboard merges answers entries with source
// "ops", a target and the reason, pages by an opaque cursor, and passes the actor and time
// filters to the store.
func TestAuditFeedIsTheMergedShape(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	for i := int64(3); i >= 1; i-- {
		action := store.AuditAction
		if i == 3 {
			action = store.UpdateGateAuditAction
		}
		f.audit.rows = append(f.audit.rows, store.AuditRow{ID: i, At: opsNow, ActorID: "staff-1", ActorName: "Ada",
			Action: action, Reason: "raise the floor", Before: json.RawMessage(`{}`), After: json.RawMessage(`{"x":1}`)})
	}
	w, p := f.call(t, http.MethodGet, api.AuditFeedPath+"?limit=2&actor=Ada&from=2026-01-01T00:00:00Z", "", servicekey.RoleViewer)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	entries := p["entries"].([]any)
	first := entries[0].(map[string]any)
	if len(entries) != 2 || first["source"] != "ops" || first["target"] != "update_gate" || p["next_cursor"] != "2" {
		t.Fatalf("page = %s", w.Body.String())
	}
	if field(first, "details", "reason") != "raise the floor" {
		t.Errorf("details = %v", first["details"])
	}
	if f.audit.last.Actor != "Ada" || f.audit.last.From == nil || f.audit.last.To != nil {
		t.Errorf("query = %+v", f.audit.last)
	}
	w, p = f.call(t, http.MethodGet, api.AuditFeedPath+"?cursor=2", "", servicekey.RoleViewer)
	if w.Code != http.StatusOK || len(p["entries"].([]any)) != 1 || p["next_cursor"] != nil {
		t.Fatalf("second page = %d %s", w.Code, w.Body.String())
	}
	for query, name := range map[string]string{"limit=0": "limit", "cursor=x": "cursor", "from=yesterday": "from"} {
		w, p := f.call(t, http.MethodGet, api.AuditFeedPath+"?"+query, "", servicekey.RoleViewer)
		if w.Code != http.StatusBadRequest || field(p, "error", "details", "field") != name {
			t.Errorf("%s = %d %s", query, w.Code, w.Body.String())
		}
	}
}
