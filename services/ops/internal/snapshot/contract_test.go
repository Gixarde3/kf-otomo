package snapshot_test

import (
	"testing"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// TestEnforcersReadWhatOpsWrites is the contract between the two halves of §6: the body
// this package marshals, read by the module every enforcer runs, and decided on.
func TestEnforcersReadWhatOpsWrites(t *testing.T) {
	m, ch := specRows()
	gates := snapshot.UpdateGateRow{Gates: []byte(`[{"channel":"live","platform":"windows","min_version":"1.5.0",
		"store_url":"https://store.example.com/game","message":{"default":"Update now."},"enforce":true}]`)}
	got, err := gatepolicy.ParseSnapshot([]byte(marshalWith(t, m, ch, gates, at("2026-10-21T09:04:11Z"))))
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 812 || got.ServerTime != at("2026-10-21T09:04:11Z") {
		t.Fatalf("revision %d server_time %v", got.Revision, got.ServerTime)
	}

	facts := gatepolicy.Facts{Class: gatepolicy.ClassSessionWrite, Channel: "live", Platform: "windows",
		ClientVersion: "1.4.2", Now: at("2026-10-21T09:05:00Z")}
	d := gatepolicy.Evaluate(got, facts)
	if d.Kind != gatepolicy.Block || d.Reason != gatepolicy.ReasonMaintenance || d.Notice == nil || d.Notice.ID != "ntc_20261021_db" {
		t.Fatalf("inside the window: %+v", d)
	}
	if body := gatepolicy.Blocked(got.Maintenance, got.Revision, "ja"); body.Error.Message != "09:30 UTC に再開します。" {
		t.Fatalf("message %q", body.Error.Message)
	}

	facts.Class = gatepolicy.ClassMatchResult
	facts.ClientVersion = "1.5.0"
	if d := gatepolicy.Evaluate(got, facts); d.Kind != gatepolicy.Warn {
		t.Fatalf("an exempt class: %+v", d)
	}

	facts.Now = at("2026-10-21T10:00:00Z")
	facts.ClientVersion = "1.4.2"
	d = gatepolicy.Evaluate(got, facts)
	if d.Kind != gatepolicy.Block || d.Reason != gatepolicy.ReasonClientOutdated || d.Need != "1.5.0" {
		t.Fatalf("after the window, below the operator's gate: %+v", d)
	}
	if d.Outdated.Details.ReleaseID != 42 || d.Update.Action.URL != "https://store.example.com/game" {
		t.Fatalf("426 %+v", d.Outdated)
	}
}

// TestEnforcersReadTheSeededState is the first snapshot of a new deployment: nulls and
// empty objects, which must read as no gate at all.
func TestEnforcersReadTheSeededState(t *testing.T) {
	m := snapshot.MaintenanceRow{Revision: 1, Mode: "off", UpdatedBy: "system", UpdatedAt: at("2026-10-21T08:00:00Z")}
	got, err := gatepolicy.ParseSnapshot([]byte(marshal(t, m, nil, at("2026-10-21T09:04:11Z"))))
	if err != nil {
		t.Fatal(err)
	}
	d := gatepolicy.Evaluate(got, gatepolicy.Facts{Class: gatepolicy.ClassSessionWrite, Channel: "live", Now: at("2026-10-21T09:05:00Z")})
	if d.Kind != gatepolicy.Allow {
		t.Fatalf("got %+v", d)
	}
}
