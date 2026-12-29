package api_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// The incident, as the console sees it: every enforcer polls holding a revision above the
// snapshot's (they fetched a hand-written row's revision, then a save came out below it),
// so each refuses the current policy. The status must say so per enforcer and must not
// call the policy applied, which a held revision "at or above" the current one used to.
func TestStatusFlagsAnEnforcerAheadOfOps(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow) // serves 812
	f.poll(t, servicekey.RoleGateway, "gw-1", 813)
	f.poll(t, servicekey.RoleAuth, "", 813)
	f.poll(t, servicekey.RoleSession, "s-1", 812)
	_, p := f.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if p["applied"] != false || p["applied_reason"] != "enforcers_ahead" {
		t.Fatalf("applied %v %v, want false enforcers_ahead", p["applied"], p["applied_reason"])
	}
	rows := enforcerRows(t, p)
	if rows["gateway/gw-1"]["ahead"] != true || rows["auth/"]["ahead"] != true || rows["session/s-1"]["ahead"] != false {
		t.Fatalf("%v", rows)
	}

	// A save above what they hold: they fetch it, and nobody is ahead any more.
	f.built.Snapshot.Revision = 814
	f.now = f.now.Add(30 * time.Second)
	for _, e := range []struct {
		role     servicekey.Role
		instance string
	}{{servicekey.RoleGateway, "gw-1"}, {servicekey.RoleAuth, ""}, {servicekey.RoleSession, "s-1"}} {
		f.poll(t, e.role, e.instance, 814)
	}
	_, p = f.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if p["applied"] != true || enforcerRows(t, p)["gateway/gw-1"]["ahead"] != false {
		t.Fatalf("after the save: %v", p)
	}
}

// AheadWatch logs one ERROR per enforcer per change, not one per check, counts them in
// ops_enforcers_ahead, logs the recovery, and does not judge against a stale snapshot.
func TestAheadWatchLogsOncePerChange(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	current := func() (snapshot.Built, bool) { return *f.built, true }
	watch := api.NewAheadWatch(current, f.seen, log)
	ctx := context.Background()
	check := func() int {
		f.built.BuiltAt = f.now.Add(-time.Second)
		return watch.Check(ctx, f.now)
	}
	errorsLogged := func() int { return strings.Count(logs.String(), "level=ERROR") }

	f.poll(t, servicekey.RoleGateway, "gw-1", 812)
	if n := check(); n != 0 || errorsLogged() != 0 || testutil.ToFloat64(watch.Collector()) != 0 {
		t.Fatalf("nobody ahead: %d, %s", n, logs.String())
	}

	f.poll(t, servicekey.RoleGateway, "gw-1", 813)
	f.poll(t, servicekey.RoleSession, "s-1", 813)
	for range 3 {
		if n := check(); n != 2 {
			t.Fatalf("ahead = %d, want 2", n)
		}
	}
	if got := errorsLogged(); got != 2 {
		t.Fatalf("%d ERROR lines over three checks, want one per enforcer:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "held_revision=813") || !strings.Contains(logs.String(), "snapshot_revision=812") {
		t.Errorf("the ERROR does not name both revisions:\n%s", logs.String())
	}
	if g := testutil.ToFloat64(watch.Collector()); g != 2 {
		t.Errorf("ops_enforcers_ahead = %v, want 2", g)
	}

	// A snapshot older than AheadSnapshotMaxAge is not judged: nothing changes.
	f.built.Snapshot.Revision = 800
	if n := watch.Check(ctx, f.now.Add(api.AheadSnapshotMaxAge+time.Second)); n != -1 || errorsLogged() != 2 {
		t.Fatalf("judged a stale snapshot: %d\n%s", n, logs.String())
	}

	// The snapshot catches up: both clear, with one INFO each and the gauge back to 0.
	f.built.Snapshot.Revision = 813
	if n := check(); n != 0 || testutil.ToFloat64(watch.Collector()) != 0 {
		t.Fatalf("after catching up: %d", n)
	}
	if got := strings.Count(logs.String(), "no longer ahead"); got != 2 {
		t.Errorf("%d recovery lines, want 2:\n%s", got, logs.String())
	}
}
