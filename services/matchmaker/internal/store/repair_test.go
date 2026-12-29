package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// The depth counts parties still waiting in a pool, claimed ones included, and none that have
// left the queue: matched, cancelled or timed out.
func TestQueueDepthCountsTheWaitingPartiesOfEachPool(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 1, 1, 1, 1)
	other, _ := enqueueParties(t, q, ctx, 2)

	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(1), newID(), 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	formActiveIn(t, q, ctx, laneOf(pool), 1, newID())
	if _, err := q.DB.Cancel(ctx, entries[3].PartyID); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	depth, err := q.DB.QueueDepth(ctx)
	if err != nil {
		t.Fatalf("QueueDepth: %v", err)
	}
	// Four queued: one claimed (still waiting), one matched, one cancelled, one queued.
	if depth[pool] != 2 || depth[other] != 1 {
		t.Fatalf("depth = %v, want %s: 2 and %s: 1", depth, pool, other)
	}
}

// dueChecks is every reservation check due now, as match ids.
func dueChecks(t *testing.T, db *store.DB, ctx context.Context) []string {
	t.Helper()
	checks, err := db.DueReservationChecks(ctx, 1000)
	if err != nil {
		t.Fatalf("DueReservationChecks: %v", err)
	}
	ids := make([]string, len(checks))
	for i, c := range checks {
		ids[i] = c.MatchID
	}
	return ids
}

// expireClaim moves a claim's deadline into the past, as if its process had died holding it.
func expireClaim(t *testing.T, db *store.DB, ctx context.Context, matchID string) {
	t.Helper()
	if _, err := db.Pool.Exec(ctx, `
		UPDATE queue_entry SET claim_expires_at = now() - interval '1 second'
		WHERE claim_match_id = $1::uuid`, matchID); err != nil {
		t.Fatal(err)
	}
}

// formActiveIn writes an active match for the lane's claimed entries on allocationID.
func formActiveIn(t *testing.T, q *store.Queue, ctx context.Context, lane store.Lane, size int, allocationID string) string {
	t.Helper()
	matchID := newID()
	claim, err := q.DB.ClaimForMatch(ctx, lane, sizeOf(size), matchID, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := q.DB.FormMatch(ctx, store.Formation{
		MatchID: matchID,
		Lane:    claim.Lane,
		Groups:  groupsOf(claim.Entries, 1),
		Placement: store.Placement{
			AllocationID: allocationID, Transport: "otomo-udp", Region: "default",
			Descriptor: []byte(`{"transport":"otomo-udp","region":"default"}`),
		},
	}); err != nil {
		t.Fatalf("form match: %v", err)
	}
	return matchID
}

// A claim that expired belongs to a formation that died somewhere between claiming and writing
// its match, possibly after the Allocator reserved a server for it. The sweep that returns the
// parties records the match id for a reservation check in the same statement, once however
// many entries the claim held, and a second sweep records nothing more (03-matchmaker §9,
// "crash between claim and reservation").
func TestAnExpiredClaimIsOwedAReservationCheck(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 1, 1)
	dead := newID()
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(2), dead, 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if slices.Contains(dueChecks(t, q.DB, ctx), dead) {
		t.Fatal("a live claim is owed a check; only a released one may be")
	}
	expireClaim(t, q.DB, ctx, dead)

	released, err := q.DB.ReleaseExpiredClaims(ctx)
	if err != nil || released < 2 {
		t.Fatalf("ReleaseExpiredClaims = %d, %v; want both entries", released, err)
	}
	for _, e := range entries {
		if row := readEntry(t, q.DB, e.EntryID); row.status != store.StatusQueued || row.claimID != nil {
			t.Fatalf("entry %s after the sweep = %+v, want queued and unclaimed", e.EntryID, row)
		}
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM reservation_check WHERE match_id = $1::uuid`, dead); n != 1 {
		t.Fatalf("reservation checks for the dead claim = %d, want exactly 1", n)
	}
	if _, err := q.DB.ReleaseExpiredClaims(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM reservation_check WHERE match_id = $1::uuid`, dead); n != 1 {
		t.Fatalf("checks after a second sweep = %d, want still 1", n)
	}
	if !slices.Contains(dueChecks(t, q.DB, ctx), dead) {
		t.Fatal("the released claim's match is not due for a check")
	}
}

// The lane's own return of expired claims, inside the next claim, records the check too: a lane
// that is formed again before the sweep runs must not lose the dead formation's match id.
func TestAClaimRetakenFromAnExpiredOneLeavesTheCheckBehind(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, _ := enqueueParties(t, q, ctx, 1)
	dead := newID()
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(1), dead, 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	expireClaim(t, q.DB, ctx, dead)

	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(1), newID(), 30*time.Second); err != nil {
		t.Fatalf("claim after the expired one: %v", err)
	}
	if !slices.Contains(dueChecks(t, q.DB, ctx), dead) {
		t.Fatal("the lane's own release of an expired claim lost the dead formation's match id")
	}
}

// ReleaseClaimForCheck is the live attempt's form: the parties go back to the queue and the match
// is recorded, in one transaction. The plain release records nothing, because it is the path for
// an attempt that never reached the Allocator or was told plainly that nothing was reserved.
func TestReleaseClaimForCheckRecordsTheMatch(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, _ := enqueueParties(t, q, ctx, 1, 1)

	plain := newID()
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(2), plain, 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if n, err := q.DB.ReleaseClaim(ctx, plain); err != nil || n != 2 {
		t.Fatalf("ReleaseClaim = %d, %v; want 2", n, err)
	}
	if slices.Contains(dueChecks(t, q.DB, ctx), plain) {
		t.Fatal("a plain release recorded a reservation check")
	}

	unsure := newID()
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(2), unsure, 30*time.Second); err != nil {
		t.Fatalf("claim again: %v", err)
	}
	if n, err := q.DB.ReleaseClaimForCheck(ctx, unsure); err != nil || n != 2 {
		t.Fatalf("ReleaseClaimForCheck = %d, %v; want 2", n, err)
	}
	if !slices.Contains(dueChecks(t, q.DB, ctx), unsure) {
		t.Fatal("ReleaseClaimForCheck did not record the match")
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM queue_entry WHERE pool_id = $1 AND status = 'queued'`, pool); n != 2 {
		t.Fatalf("queued entries after the release = %d, want 2", n)
	}
	// Twice is harmless: a retried release finds nothing claimed and the check already there.
	if _, err := q.DB.ReleaseClaimForCheck(ctx, unsure); err != nil {
		t.Fatalf("second ReleaseClaimForCheck: %v", err)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM reservation_check WHERE match_id = $1::uuid`, unsure); n != 1 {
		t.Fatalf("checks after a retried release = %d, want 1", n)
	}
}

// A deferred check is not due until its time, and a resolved one is gone. A check whose match was
// written after all says so, because releasing that match's server would end a match people are
// playing.
func TestReservationChecksDeferResolveAndKnowAFormedMatch(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, _ := enqueueParties(t, q, ctx, 1)

	later := newID()
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(1), later, 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := q.DB.ReleaseClaimForCheck(ctx, later); err != nil {
		t.Fatal(err)
	}
	if err := q.DB.DeferReservationCheck(ctx, later, time.Hour); err != nil {
		t.Fatalf("DeferReservationCheck: %v", err)
	}
	if slices.Contains(dueChecks(t, q.DB, ctx), later) {
		t.Fatal("a check deferred an hour is due now")
	}
	if n := countOf(t, q.DB, `SELECT attempts FROM reservation_check WHERE match_id = $1::uuid`, later); n != 1 {
		t.Fatalf("attempts after one deferral = %d, want 1", n)
	}
	if err := q.DB.ResolveReservationCheck(ctx, later); err != nil {
		t.Fatalf("ResolveReservationCheck: %v", err)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM reservation_check WHERE match_id = $1::uuid`, later); n != 0 {
		t.Fatalf("checks after resolving = %d, want 0", n)
	}

	formed := formActiveIn(t, q, ctx, laneOf(pool), 1, newID())
	if _, err := q.DB.Pool.Exec(ctx, `INSERT INTO reservation_check (match_id) VALUES ($1::uuid)`, formed); err != nil {
		t.Fatal(err)
	}
	// And one for a match that was never written. Only this test's own checks are judged: the
	// database is shared, and checks other tests left behind are not this test's business.
	unwritten := newID()
	if _, err := q.DB.Pool.Exec(ctx, `INSERT INTO reservation_check (match_id) VALUES ($1::uuid)`, unwritten); err != nil {
		t.Fatal(err)
	}
	checks, err := q.DB.DueReservationChecks(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range checks {
		switch c.MatchID {
		case formed:
			seen[formed] = true
			if !c.Formed {
				t.Error("a check for an active match does not say the match was formed")
			}
		case unwritten:
			seen[unwritten] = true
			if c.Formed {
				t.Error("a check for a match that was never written says it was formed")
			}
		}
	}
	if !seen[formed] || !seen[unwritten] {
		t.Fatalf("due checks found %v, want both the formed and the unwritten match", seen)
	}
}

// The active-match pass takes active matches only, the least recently checked first, and only
// once they have been running for minAge: a match formed a moment ago has a callback on its way
// and nothing to repair. Marking one checked sends it to the back.
func TestActiveMatchesToCheckTakesTheLeastRecentlyCheckedFirst(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, _ := enqueueParties(t, q, ctx, 1, 1, 1)
	lane := laneOf(pool)
	first := formActiveIn(t, q, ctx, lane, 1, newID())
	second := formActiveIn(t, q, ctx, lane, 1, newID())
	young := formActiveIn(t, q, ctx, lane, 1, newID())
	if _, err := q.DB.Pool.Exec(ctx, `
		UPDATE match SET reserved_at = now() - interval '10 minutes'
		WHERE match_id = ANY($1::uuid[])`, []string{first, second}); err != nil {
		t.Fatal(err)
	}

	ours := func() []string {
		t.Helper()
		matches, err := q.DB.ActiveMatchesToCheck(ctx, time.Minute, 1000)
		if err != nil {
			t.Fatalf("ActiveMatchesToCheck: %v", err)
		}
		var ids []string
		for _, m := range matches {
			if m.MatchID == first || m.MatchID == second || m.MatchID == young {
				if m.AllocationID == "" {
					t.Errorf("match %s has no allocation id", m.MatchID)
				}
				ids = append(ids, m.MatchID)
			}
		}
		return ids
	}

	if got := ours(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("to check = %v, want %v (oldest first, the young one not yet)", got, []string{first, second})
	}
	if err := q.DB.MarkMatchChecked(ctx, first); err != nil {
		t.Fatalf("MarkMatchChecked: %v", err)
	}
	if got := ours(); !slices.Equal(got, []string{second, first}) {
		t.Fatalf("after checking %s: %v, want it last", first, got)
	}

	if _, err := q.DB.Pool.Exec(ctx, `UPDATE match SET status = 'ended', ended_at = now() WHERE match_id = $1::uuid`, second); err != nil {
		t.Fatal(err)
	}
	if got := ours(); !slices.Equal(got, []string{first}) {
		t.Fatalf("after %s ended: %v, want only %s", second, got, first)
	}
}

// WithdrawClaimed takes a claimed entry out of the queue for good, but only while this formation's
// claim holds it: an entry another formation claimed, or one already back in the queue, is left
// alone. It is what formation does with a party Session no longer has (#199: force-disband).
func TestWithdrawClaimedTakesOnlyThisClaimsEntry(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 1, 1)
	mine := newID()
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(2), mine, 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}

	if err := q.DB.WithdrawClaimed(ctx, entries[0].EntryID, newID()); err != nil {
		t.Fatalf("WithdrawClaimed under another match: %v", err)
	}
	if row := readEntry(t, q.DB, entries[0].EntryID); row.status != store.StatusClaimed {
		t.Fatalf("entry under another match's id = %+v, want still claimed", row)
	}

	if err := q.DB.WithdrawClaimed(ctx, entries[0].EntryID, mine); err != nil {
		t.Fatalf("WithdrawClaimed: %v", err)
	}
	if row := readEntry(t, q.DB, entries[0].EntryID); row.status != store.StatusCancelled || row.claimID != nil {
		t.Fatalf("withdrawn entry = %+v, want cancelled and unclaimed", row)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM queue_entry WHERE entry_id = $1::uuid AND ended_at IS NOT NULL`, entries[0].EntryID); n != 1 {
		t.Fatal("a withdrawn entry has no ended_at")
	}
	if row := readEntry(t, q.DB, entries[1].EntryID); row.status != store.StatusClaimed {
		t.Fatalf("the other entry = %+v, want still claimed by the attempt", row)
	}
	// The party is free: it holds no live entry, so it could queue again if it still existed.
	if n := liveRows(t, q.DB, entries[0].PartyID); n != 0 {
		t.Fatalf("live entries for the withdrawn party = %d, want 0", n)
	}
}
