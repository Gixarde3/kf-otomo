package recording_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/testdb"
)

// TestExportPlayerListsWhatPatchHoldsAboutThem: the uploads and memberships with their ids and
// metadata (no bytes), the reports filed, the quota days and the moderation of their uploads; a
// player with nothing gets empty sections.
func TestExportPlayerListsWhatPatchHoldsAboutThem(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	own := playerRec(matchID, []byte("mine"), hostA, peerB)
	other := playerRec("33333333-3333-4333-8333-333333333333", []byte("theirs"), peerC, hostA)
	for _, r := range []recording.Recording{own, other} {
		if _, _, err := repo.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.AddReport(ctx, other.ID, hostA, "spam", "loud"); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := repo.ReserveQuota(ctx, hostA, 10, 5, 1000); !ok {
		t.Fatal("quota")
	}
	if _, err := repo.Apply(ctx, own.ID, recording.Action{Kind: "hide", Actor: "staff-1", Note: "check"}); err != nil {
		t.Fatal(err)
	}

	x, err := repo.ExportPlayer(ctx, hostA)
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]string{}
	for _, r := range x.Recordings {
		roles[r.ID] = r.Role
	}
	if roles[own.ID] != "uploader" || roles[other.ID] != "participant" || len(x.Recordings) != 2 {
		t.Fatalf("recordings = %+v", x.Recordings)
	}
	if len(x.ReportsFiled) != 1 || x.ReportsFiled[0].Note != "loud" || len(x.UploadQuota) != 1 || x.UploadQuota[0].Uploads != 1 {
		t.Fatalf("reports %+v quota %+v", x.ReportsFiled, x.UploadQuota)
	}
	if len(x.Moderation) != 1 || x.Moderation[0].Action != "hide" {
		t.Fatalf("moderation = %+v", x.Moderation)
	}
	b, err := json.Marshal(x)
	if err != nil {
		t.Fatal(err)
	}
	// The staff account that acted is not the player's data.
	if strings.Contains(string(b), "staff-1") {
		t.Fatalf("export names the staff account: %s", b)
	}

	none, err := repo.ExportPlayer(ctx, "00000000-0000-4000-8000-0000000000ff")
	if err != nil || none.Recordings == nil || len(none.Recordings) != 0 || none.Moderation == nil {
		t.Fatalf("empty export = %+v, %v", none, err)
	}

	_, _, rows, err := repo.ErasePlayerCounted(ctx, hostA)
	if err != nil || rows["recording_report"] != 1 || rows["recording_upload_quota"] != 1 {
		t.Fatalf("erase counts = %v, %v", rows, err)
	}
	_, _, rows, err = repo.ErasePlayerCounted(ctx, hostA)
	if err != nil || rows["recording_report"] != 0 || rows["recording_upload_quota"] != 0 {
		t.Fatalf("second erase = %v, %v", rows, err)
	}
}

// TestPruneHistoryKeepsOpenReportsAndToday: resolved reports and past quota days older than their
// period go; an open report, today's counter and (with zero) the moderation log stay.
func TestPruneHistoryKeepsOpenReportsAndToday(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	a := playerRec(matchID, []byte("a"), hostA, peerB)
	if _, _, err := repo.Put(ctx, a); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{peerB, peerC} {
		if _, err := repo.AddReport(ctx, a.ID, who, "spam", ""); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _, _ := repo.ReserveQuota(ctx, hostA, 10, 5, 1000); !ok {
		t.Fatal("quota")
	}
	pool, err := pgxpool.New(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	old := time.Now().Add(-400 * 24 * time.Hour)
	for _, q := range []string{
		`UPDATE recording_report SET resolved_at = $1, resolved_by = 'staff', created_at = $1 WHERE reporter = '` + peerB + `'`,
		`UPDATE recording_report SET created_at = $1 WHERE reporter = '` + peerC + `'`,
		`INSERT INTO recording_upload_quota (player_id, day, uploads, bytes) VALUES ('` + peerB + `', $1::date, 1, 1)`,
		`INSERT INTO recording_moderation_log (recording_id, actor, action, created_at) VALUES ('x', 'staff', 'hide', $1)`,
	} {
		if _, err := pool.Exec(ctx, q, old); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	got, err := repo.PruneHistory(ctx, recording.HistoryRetention{ResolvedReports: 180 * 24 * time.Hour, UploadQuota: 30 * 24 * time.Hour}, time.Now(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if got["recording_report"] != 1 || got["recording_upload_quota"] != 1 {
		t.Fatalf("pruned = %v", got)
	}
	var reports, quota, logs int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM recording_report`).Scan(&reports)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM recording_upload_quota`).Scan(&quota)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM recording_moderation_log`).Scan(&logs)
	if reports != 1 || quota != 1 || logs != 1 {
		t.Fatalf("left: %d reports (want the open one), %d quota rows (want today's), %d log rows (kept)", reports, quota, logs)
	}
}

// TestPruneSkipsWhileAnotherCopyHoldsTheLock: a second copy's history prune does nothing.
func TestPruneSkipsWhileAnotherCopyHoldsTheLock(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, recording.SweepLockKey); err != nil {
		t.Fatal(err)
	}
	h := recording.HistoryRetention{ResolvedReports: 24 * time.Hour}
	if _, ran, err := repo.PruneHistoryExclusive(ctx, h, time.Now(), 10); err != nil || ran {
		t.Fatalf("prune under another copy's lock: ran %v, %v", ran, err)
	}
	_ = tx.Rollback(ctx)
	if _, ran, err := repo.PruneHistoryExclusive(ctx, h, time.Now(), 10); err != nil || !ran {
		t.Fatalf("prune after the lock was released: ran %v, %v", ran, err)
	}
}
