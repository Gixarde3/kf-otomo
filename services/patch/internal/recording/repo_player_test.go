package recording_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/testdb"
)

// Database-backed tests for the player-upload half of the index: visibility, quota, reports,
// moderation, erasure and the retention sweep. They skip without
// PATCH_TEST_RECORDINGS_DATABASE_URL, like the rest of this package.

const (
	hostA   = "00000000-0000-4000-8000-00000000000a"
	peerB   = "00000000-0000-4000-8000-00000000000b"
	peerC   = "00000000-0000-4000-8000-00000000000c"
	matchID = "11111111-1111-4111-8111-111111111111"
)

// playerRec is a recording the way the host upload builds it.
func playerRec(id string, content []byte, host string, players ...string) recording.Recording {
	r := fixture(id, content, append([]string{host}, players...)...)
	r.Origin = recording.OriginPlayer
	r.Uploader = host
	r.ReleaseID = 7
	r.Visibility = recording.VisibilityParticipants
	r.Tags = []string{"u:fun"}
	return r
}

func TestPlayerRecordingIsPrivateUntilStaffApprove(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := playerRec(matchID, []byte("a replay"), hostA, peerB)
	stored, created, err := repo.Put(ctx, rec)
	if err != nil || !created {
		t.Fatalf("Put: created=%v err=%v", created, err)
	}
	if stored.Origin != "player" || stored.Uploader != hostA || stored.ReleaseID != 7 || stored.Visibility != "participants" {
		t.Errorf("stored = %+v", stored)
	}

	// A participant reads it; an outsider does not, in the bytes route, the tag list or by id.
	if _, err := repo.GetForPlayer(ctx, matchID, peerB); err != nil {
		t.Errorf("participant: %v", err)
	}
	if _, err := repo.GetForPlayer(ctx, matchID, peerC); !errors.Is(err, recording.ErrNotFound) {
		t.Errorf("outsider GetForPlayer = %v, want ErrNotFound", err)
	}
	if got, _ := repo.ListByTag(ctx, "u:fun", 10); len(got) != 0 {
		t.Errorf("an unapproved player recording is listed by tag: %v", got)
	}
	if got, _ := repo.ByIDs(ctx, []string{matchID}); len(got) != 0 {
		t.Errorf("an unapproved player recording is served by a curated list: %v", got)
	}

	// Asking for public changes nothing for players...
	if _, err := repo.SetVisibility(ctx, matchID, hostA, recording.VisibilityPending); err != nil {
		t.Fatalf("SetVisibility: %v", err)
	}
	if got, _ := repo.ListByTag(ctx, "u:fun", 10); len(got) != 0 {
		t.Error("a pending recording is listed")
	}
	// ...and only the uploader may ask.
	if _, err := repo.SetVisibility(ctx, matchID, peerB, recording.VisibilityPending); !errors.Is(err, recording.ErrNotFound) {
		t.Errorf("non-uploader SetVisibility = %v, want ErrNotFound", err)
	}
	if _, err := repo.SetVisibility(ctx, matchID, hostA, recording.VisibilityPublic); !errors.Is(err, recording.ErrInvalidVisibility) {
		t.Errorf("asking for public = %v, want ErrInvalidVisibility", err)
	}

	row, err := repo.Apply(ctx, matchID, recording.Action{Kind: "approve", Actor: "staff-1", Pin: true, Tags: []string{"featured"}})
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if row.Visibility != "public" || !row.Pinned || row.ModeratedBy != "staff-1" {
		t.Errorf("approved row = %+v", row)
	}
	if got, _ := repo.ListByTag(ctx, "featured", 10); len(got) != 1 {
		t.Errorf("an approved recording is not listed under the staff tag: %v", got)
	}
	if _, err := repo.GetForPlayer(ctx, matchID, peerC); err != nil {
		t.Errorf("an approved recording is not readable by an outsider: %v", err)
	}

	// Hiding withdraws it from every player route, the participants' included.
	if _, err := repo.Apply(ctx, matchID, recording.Action{Kind: "hide", Actor: "staff-1"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{hostA, peerB, peerC} {
		if _, err := repo.GetForPlayer(ctx, matchID, p); !errors.Is(err, recording.ErrNotFound) {
			t.Errorf("hidden recording readable by %s: %v", p, err)
		}
	}
	if got, _ := repo.ListForPlayer(ctx, hostA, 10); len(got) != 0 {
		t.Error("a hidden recording is in the host's own list")
	}
}

func TestServerRecordingsKeepTheirOldVisibility(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := fixture("server-match", []byte("from a server"), hostA)
	rec.Tags = []string{"featured"}
	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatal(err)
	}
	// Listed to everyone by tag, bytes still participants-only: exactly the old behaviour.
	if got, _ := repo.ListByTag(ctx, "featured", 10); len(got) != 1 || got[0].Origin != "server" {
		t.Errorf("ListByTag = %v", got)
	}
	if _, err := repo.GetForPlayer(ctx, "server-match", peerC); !errors.Is(err, recording.ErrNotFound) {
		t.Errorf("outsider bytes = %v, want ErrNotFound", err)
	}
	// Listed to everyone, but only its participants may report it: an open report exempts a
	// recording from retention, and a stranger must not be able to keep one alive.
	if _, err := repo.GetVisible(ctx, "server-match", peerC); !errors.Is(err, recording.ErrNotFound) {
		t.Errorf("a stranger can report a server recording: %v", err)
	}
	if _, err := repo.GetVisible(ctx, "server-match", hostA); err != nil {
		t.Errorf("a participant cannot report it: %v", err)
	}
}

func TestPlayerUploadIsConflictingForAnotherUploader(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	if _, _, err := repo.Put(ctx, playerRec(matchID, []byte("one"), hostA)); err != nil {
		t.Fatal(err)
	}
	other := playerRec(matchID, []byte("one"), peerB)
	if _, _, err := repo.Put(ctx, other); !errors.Is(err, recording.ErrConflict) {
		t.Errorf("another uploader with the same bytes = %v, want ErrConflict", err)
	}
}

func TestQuotaIsReservedAndGivenBack(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	const maxUploads, maxBytes = 2, int64(100)

	ok, day, err := repo.ReserveQuota(ctx, hostA, 60, maxUploads, maxBytes)
	if err != nil || !ok || day == "" {
		t.Fatalf("first: ok=%v day=%q err=%v", ok, day, err)
	}
	if ok, _, _ := repo.ReserveQuota(ctx, hostA, 60, maxUploads, maxBytes); ok {
		t.Error("a second 60-byte upload fit a 100-byte day")
	}
	if ok, _, _ := repo.ReserveQuota(ctx, hostA, 40, maxUploads, maxBytes); !ok {
		t.Error("a 40-byte upload did not fit the remaining 40 bytes")
	}
	if ok, _, _ := repo.ReserveQuota(ctx, hostA, 1, maxUploads, maxBytes); ok {
		t.Error("a third upload fit a two-upload day")
	}
	if err := repo.ReleaseQuota(ctx, hostA, day, 40); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := repo.ReserveQuota(ctx, hostA, 40, maxUploads, maxBytes); !ok {
		t.Error("a refunded allowance was not usable again")
	}
	// Another player has their own day, and an oversize first upload never inserts.
	if ok, _, _ := repo.ReserveQuota(ctx, peerB, 60, maxUploads, maxBytes); !ok {
		t.Error("another player shares the allowance")
	}
	if ok, _, _ := repo.ReserveQuota(ctx, peerC, 101, maxUploads, maxBytes); ok {
		t.Error("an upload larger than the daily allowance fit on a fresh day")
	}
}

func TestReportsAreIdempotentAndResolvedByADecision(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := playerRec(matchID, []byte("reported"), hostA, peerB)
	rec.Visibility = recording.VisibilityPublic
	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatal(err)
	}

	if created, err := repo.AddReport(ctx, matchID, peerB, "cheating", "looks scripted"); err != nil || !created {
		t.Fatalf("first report: created=%v err=%v", created, err)
	}
	if created, _ := repo.AddReport(ctx, matchID, peerB, "spam", ""); created {
		t.Error("a second report by the same player counted")
	}
	if _, err := repo.AddReport(ctx, matchID, peerC, "bogus", ""); !errors.Is(err, recording.ErrInvalidReason) {
		t.Errorf("bogus reason = %v", err)
	}
	if _, err := repo.AddReport(ctx, "no-such", peerC, "abuse", ""); !errors.Is(err, recording.ErrNotFound) {
		t.Errorf("report of a missing recording = %v", err)
	}
	if n, _ := repo.ReportsSince(ctx, peerB, time.Now().Add(-time.Hour)); n != 1 {
		t.Errorf("ReportsSince = %d, want 1", n)
	}

	queue, err := repo.Queue(ctx, recording.QueueFilter{Limit: 10})
	if err != nil || len(queue) != 1 || queue[0].OpenReports != 1 || queue[0].Reasons["cheating"] != 1 {
		t.Fatalf("queue = %+v err=%v", queue, err)
	}
	detail, err := repo.Detail(ctx, matchID)
	if err != nil || len(detail.Reports) != 1 || detail.Reports[0].Note != "looks scripted" || len(detail.PlayerIDs) != 2 {
		t.Fatalf("detail = %+v err=%v", detail, err)
	}

	if _, err := repo.Apply(ctx, matchID, recording.Action{Kind: "dismiss", Actor: "staff-2", Note: "fine"}); err != nil {
		t.Fatal(err)
	}
	if queue, _ := repo.Queue(ctx, recording.QueueFilter{Limit: 10}); len(queue) != 0 {
		t.Errorf("a dismissed report is still queued: %+v", queue)
	}
	detail, _ = repo.Detail(ctx, matchID)
	if len(detail.History) != 1 || detail.History[0].Action != "dismiss" || detail.History[0].Actor != "staff-2" {
		t.Errorf("history = %+v", detail.History)
	}
	if detail.Reports[0].ResolvedBy != "staff-2" {
		t.Errorf("report not resolved by the actor: %+v", detail.Reports[0])
	}
}

func TestQueueShowsPendingAndFiltersByState(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	pending := playerRec(matchID, []byte("p1"), hostA)
	pending.Visibility = recording.VisibilityPending
	quiet := playerRec("22222222-2222-4222-8222-222222222222", []byte("p2"), peerB)
	for _, r := range []recording.Recording{pending, quiet} {
		if _, _, err := repo.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := repo.Queue(ctx, recording.QueueFilter{Limit: 10})
	if err != nil || len(rows) != 1 || rows[0].ID != matchID {
		t.Fatalf("needs_review = %+v err=%v", rows, err)
	}
	all, _ := repo.Queue(ctx, recording.QueueFilter{State: "all", Limit: 10})
	if len(all) != 2 {
		t.Errorf("all = %d rows", len(all))
	}
	byUploader, _ := repo.Queue(ctx, recording.QueueFilter{State: "all", Uploader: peerB, Limit: 10})
	if len(byUploader) != 1 || byUploader[0].Uploader != peerB {
		t.Errorf("by uploader = %+v", byUploader)
	}
	if _, err := repo.Queue(ctx, recording.QueueFilter{State: "bogus", Limit: 1}); err == nil {
		t.Error("an unknown state was accepted")
	}
	if st, err := repo.Stats(ctx); err != nil || st.Recordings != 2 || st.Pending != 1 {
		t.Errorf("stats = %+v err=%v", st, err)
	}
}

func TestStaffDeleteKeepsTheHistory(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := playerRec(matchID, []byte("to delete"), hostA)
	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatal(err)
	}
	sha, err := repo.DeleteByStaff(ctx, matchID, "admin-1", "abuse")
	if err != nil || sha != rec.SHA256 {
		t.Fatalf("DeleteByStaff = %q, %v", sha, err)
	}
	if _, err := repo.DeleteByStaff(ctx, matchID, "admin-1", ""); !errors.Is(err, recording.ErrNotFound) {
		t.Errorf("second delete = %v, want ErrNotFound", err)
	}
	if _, err := repo.Apply(ctx, matchID, recording.Action{Kind: "hide", Actor: "x"}); !errors.Is(err, recording.ErrNotFound) {
		t.Errorf("Apply on a deleted recording = %v", err)
	}
}

func TestErasePlayerRemovesUploadsMembershipsReportsAndQuota(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	own := playerRec(matchID, []byte("mine"), hostA, peerB)
	other := playerRec("33333333-3333-4333-8333-333333333333", []byte("theirs"), peerC, hostA, peerB)
	solo := playerRec("44444444-4444-4444-8444-444444444444", []byte("only a"), peerC)
	solo.Players = []string{hostA}
	for _, r := range []recording.Recording{own, other, solo} {
		if _, _, err := repo.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.AddReport(ctx, other.ID, hostA, "spam", ""); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := repo.ReserveQuota(ctx, hostA, 10, 5, 1000); !ok {
		t.Fatal("quota")
	}

	removed, memberships, err := repo.ErasePlayer(ctx, hostA)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, x := range removed {
		ids[x.ID] = true
	}
	// Their own upload (and its member rows with it) and the one that lost its only member go;
	// memberships counts the other two recordings they were in. The other survives with
	// the rest of its players.
	if !ids[matchID] || !ids[solo.ID] || ids[other.ID] || memberships != 2 {
		t.Errorf("removed=%v memberships=%d", ids, memberships)
	}
	left, err := repo.Get(ctx, other.ID)
	if err != nil {
		t.Fatalf("a recording another player uploaded was removed: %v", err)
	}
	for _, p := range left.Players {
		if p == hostA {
			t.Error("the erased player is still a participant")
		}
	}
	if n, _ := repo.ReportsSince(ctx, hostA, time.Now().Add(-time.Hour)); n != 0 {
		t.Error("the erased player's report survived")
	}
	if ok, _, _ := repo.ReserveQuota(ctx, hostA, 1000, 1, 1000); !ok {
		t.Error("the erased player's quota row survived")
	}
	// Idempotent.
	if removed, memberships, err := repo.ErasePlayer(ctx, hostA); err != nil || len(removed) != 0 || memberships != 0 {
		t.Errorf("second erase = %v %d %v", removed, memberships, err)
	}
}

func TestSweepSparesPinnedReportedAndProtected(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	put := func(id, body string) {
		t.Helper()
		if _, _, err := repo.Put(ctx, fixture(id, []byte(body), hostA)); err != nil {
			t.Fatal(err)
		}
	}
	put("old-plain", "1")
	put("old-pinned", "2")
	put("old-reported", "3")
	put("old-curated", "4")
	put("fresh", "5")
	if _, err := repo.Apply(ctx, "old-pinned", recording.Action{Kind: "approve", Actor: "s", Pin: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddReport(ctx, "old-reported", peerB, "spam", ""); err != nil {
		t.Fatal(err)
	}
	// Age everything except "fresh" by backdating through the same pool the repo uses.
	backdate(t, "old-plain", "old-pinned", "old-reported", "old-curated")

	cut := time.Now().Add(-24 * time.Hour)
	removed, err := repo.SweepExpired(ctx, &cut, &cut, []string{"old-curated"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0].ID != "old-plain" {
		t.Fatalf("removed = %+v, want only old-plain", removed)
	}
	for _, id := range []string{"old-pinned", "old-reported", "old-curated", "fresh"} {
		if _, err := repo.Get(ctx, id); err != nil {
			t.Errorf("%s was swept: %v", id, err)
		}
	}
	// Once the report is resolved the recording is eligible again.
	if _, err := repo.Apply(ctx, "old-reported", recording.Action{Kind: "dismiss", Actor: "s"}); err != nil {
		t.Fatal(err)
	}
	removed, _ = repo.SweepExpired(ctx, &cut, &cut, nil, 10)
	if len(removed) != 2 {
		t.Errorf("after resolving: removed = %+v, want old-reported and old-curated", removed)
	}
}

func TestPlayerMetaDoesNotChangeTheStoredServerPath(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	stored, _, err := repo.Put(ctx, fixture("srv", []byte("x"), hostA))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Origin != "server" || stored.Uploader != "" || stored.Visibility != "participants" || stored.ReleaseID != 0 {
		t.Errorf("a server recording = %+v", stored)
	}
}

// backdate makes the named recordings 48 hours old, through a second connection to the test
// database (the repository has no reason to expose a way to forge created_at).
func backdate(t *testing.T, ids ...string) {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(context.Background(),
		`UPDATE recording SET created_at = now() - interval '48 hours' WHERE recording_id = ANY($1)`, ids); err != nil {
		t.Fatal(err)
	}
}

// H2: server recordings have their own retention, off unless set.
func TestSweepKeepsServerRecordingsUnlessTheirRetentionIsSet(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	if _, _, err := repo.Put(ctx, fixture("srv-old", []byte("s"), hostA)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.Put(ctx, playerRec(matchID, []byte("p"), hostA)); err != nil {
		t.Fatal(err)
	}
	backdate(t, "srv-old", matchID)
	cut := time.Now().Add(-24 * time.Hour)

	removed, err := repo.SweepExpired(ctx, &cut, nil, nil, 10)
	if err != nil || len(removed) != 1 || removed[0].ID != matchID {
		t.Fatalf("player retention only: removed=%+v err=%v", removed, err)
	}
	if _, err := repo.Get(ctx, "srv-old"); err != nil {
		t.Errorf("a server recording was swept with its retention off: %v", err)
	}
	if removed, _ := repo.SweepExpired(ctx, nil, nil, nil, 10); len(removed) != 0 {
		t.Errorf("both off swept %+v", removed)
	}
	if removed, _ := repo.SweepExpired(ctx, nil, &cut, nil, 10); len(removed) != 1 || removed[0].ID != "srv-old" {
		t.Errorf("server retention set: removed=%+v", removed)
	}
}

// M5: an unresolved report exempts a recording only for ReportExemption, and only so many are kept.
func TestReportExemptionExpiresAndOpenReportsAreCapped(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	if _, _, err := repo.Put(ctx, playerRec(matchID, []byte("reported long ago"), hostA)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddReport(ctx, matchID, peerB, "spam", ""); err != nil {
		t.Fatal(err)
	}
	backdate(t, matchID)
	cut := time.Now().Add(-24 * time.Hour)

	if removed, _ := repo.SweepExpired(ctx, &cut, &cut, nil, 10); len(removed) != 0 {
		t.Fatalf("a fresh report did not exempt: %+v", removed)
	}
	pool, err := pgxpool.New(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `UPDATE recording_report SET created_at = now() - interval '91 days'`); err != nil {
		t.Fatal(err)
	}
	if removed, _ := repo.SweepExpired(ctx, &cut, &cut, nil, 10); len(removed) != 1 {
		t.Errorf("a 91-day-old unresolved report still exempts: %+v", removed)
	}

	// The cap on open reports per recording.
	if _, _, err := repo.Put(ctx, playerRec("66666666-6666-4666-8666-666666666666", []byte("popular"), hostA)); err != nil {
		t.Fatal(err)
	}
	id := "66666666-6666-4666-8666-666666666666"
	for i := 0; i < recording.MaxOpenReports+10; i++ {
		reporter := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		if _, err := repo.AddReport(ctx, id, reporter, "spam", ""); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM recording_report WHERE recording_id = $1`, id).Scan(&n); err != nil || n != recording.MaxOpenReports {
		t.Errorf("open reports kept = %d (%v), want %d", n, err, recording.MaxOpenReports)
	}
}

// M2: a staff delete of a player recording leaves a tombstone; pruning forgets it.
func TestStaffDeleteLeavesATombstoneThatPrunes(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	if _, _, err := repo.Put(ctx, playerRec(matchID, []byte("bad"), hostA)); err != nil {
		t.Fatal(err)
	}
	if yes, _ := repo.Tombstoned(ctx, matchID); yes {
		t.Fatal("tombstoned before any delete")
	}
	if _, err := repo.DeleteByStaff(ctx, matchID, "admin-1", "abuse"); err != nil {
		t.Fatal(err)
	}
	if yes, err := repo.Tombstoned(ctx, matchID); err != nil || !yes {
		t.Fatalf("Tombstoned = %v, %v", yes, err)
	}
	// A server recording is not tombstoned: its id is the producer's to reuse.
	if _, _, err := repo.Put(ctx, fixture("srv", []byte("x"), hostA)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.DeleteByStaff(ctx, "srv", "admin-1", ""); err != nil {
		t.Fatal(err)
	}
	if yes, _ := repo.Tombstoned(ctx, "srv"); yes {
		t.Error("a server recording left a tombstone")
	}
	if n, _ := repo.PruneTombstones(ctx, time.Now().Add(time.Hour)); n != 1 {
		t.Errorf("pruned %d, want 1", n)
	}
	if yes, _ := repo.Tombstoned(ctx, matchID); yes {
		t.Error("a pruned tombstone still refuses")
	}
}

// M1: if anything staff-visible changes on an approved player recording, it goes back to review.
func TestChangeToAnApprovedRecordingSendsItBackToReview(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := playerRec(matchID, []byte("approved"), hostA, peerB)
	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Apply(ctx, matchID, recording.Action{Kind: "approve", Actor: "s"}); err != nil {
		t.Fatal(err)
	}
	same, _, err := repo.Put(ctx, rec)
	if err != nil || same.Visibility != "public" {
		t.Fatalf("an identical Put changed visibility: %q %v", same.Visibility, err)
	}
	more := rec
	more.Tags = []string{"u:fun", "u:extra"}
	changed, _, err := repo.Put(ctx, more)
	if err != nil {
		t.Fatal(err)
	}
	if changed.Visibility != "public_pending" {
		t.Errorf("visibility after the tags grew = %q, want public_pending", changed.Visibility)
	}
}

// The existing tag-count constraint also bounds a player recording's tags.
func TestTooManyTagsAreRefusedByTheDatabase(t *testing.T) {
	repo := newRepo(t)
	rec := playerRec(matchID, []byte("tags"), hostA)
	for i := 0; i < 17; i++ {
		rec.Tags = append(rec.Tags, fmt.Sprintf("u:t%d", i))
	}
	rec.Tags = rec.Tags[1:] // 17 distinct, bypassing Validate by calling Put directly
	if _, _, err := repo.Put(context.Background(), rec); err == nil {
		t.Error("17 tags were stored")
	}
}

func TestReferencedSHAsReportsTheNamedSubset(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := fixture("r1", []byte("named"), hostA)
	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatal(err)
	}
	other := digest([]byte("unnamed"))
	got, err := repo.ReferencedSHAs(ctx, []string{rec.SHA256, other})
	if err != nil || !got[rec.SHA256] || got[other] || len(got) != 1 {
		t.Errorf("ReferencedSHAs = %v, %v", got, err)
	}
}
