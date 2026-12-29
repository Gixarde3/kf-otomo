package store_test

import (
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/store"
)

// TestSubjectExportAndErase: the export is every row filed under one HMAC, and the erase removes
// exactly those, idempotently, leaving another player's rows and the aggregates in place.
func TestSubjectExportAndErase(t *testing.T) {
	db, ctx := open(t)
	now := time.Now()
	const me, other = "hmac-subject", "hmac-other"
	if _, err := db.WriteBatch(ctx, store.BatchWrite{PlayerHMAC: me, Now: now, Batch: batch(t, start)}); err != nil {
		t.Fatal(err)
	}
	r := report("1.4.2", "T", "boom")
	js, err := r.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	fp := r.Fingerprint()
	for _, who := range []string{me, other} {
		if _, err := db.WriteCrash(ctx, store.CrashWrite{
			EventID: uuid.New(), PlayerHMAC: who, Now: now, Report: r, ReportJSON: js,
			Fingerprint: fp.Fingerprint, Frames: fp.Frames, LogStored: who == me, LogBytes: 10, GroupEventCap: 5, RegressionMinPlayers: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO crash_regression_vote (group_id, player_hmac) SELECT id, $1 FROM crash_group LIMIT 1`, me); err != nil {
		t.Fatal(err)
	}

	got, err := db.ExportSubject(ctx, me)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sessions) != 1 || len(got.Devices) != 1 || len(got.Crashes) != 1 || len(got.RegressionVotes) != 1 {
		t.Fatalf("export = %d sessions, %d devices, %d crashes, %d votes", len(got.Sessions), len(got.Devices), len(got.Crashes), len(got.RegressionVotes))
	}

	e, err := db.EraseSubject(ctx, me)
	if err != nil {
		t.Fatal(err)
	}
	if e.Sessions != 1 || e.Crashes != 1 || e.RegressionVotes != 1 || len(e.Logs) != 1 {
		t.Fatalf("erase = %+v", e)
	}
	if again, err := db.EraseSubject(ctx, me); err != nil || again.Sessions+again.Crashes+again.RegressionVotes != 0 {
		t.Fatalf("repeat erase = %+v, %v", again, err)
	}
	if n := scalar[int64](t, db, ctx, `SELECT count(*) FROM crash_event WHERE player_hmac = $1`, other); n != 1 {
		t.Fatalf("the other player's crash: %d rows", n)
	}
	if n := scalar[int64](t, db, ctx, `SELECT count(*) FROM crash_group`); n != 1 {
		t.Fatalf("crash groups: %d, want the aggregate kept", n)
	}
	if n := scalar[int64](t, db, ctx, `SELECT count(*) FROM device_profile`); n != 1 {
		t.Fatalf("device profiles: %d, want kept", n)
	}
}
