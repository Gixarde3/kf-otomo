package store_test

import (
	"context"
	"sync"
	"testing"

	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// A revision is never handed out at or below one already stored or held by an enforcer
// (R6). Each test here starts from the sequence as the package's other tests left it and
// only ever moves revisions up, so it neither depends on nor disturbs their numbers.

// sequenceNext is the value nextval('ops_snapshot_revision') would return now.
func sequenceNext(t *testing.T, ctx context.Context, db *store.DB) int64 {
	t.Helper()
	var last int64
	var called bool
	if err := db.Pool.QueryRow(ctx, `SELECT last_value, is_called FROM ops_snapshot_revision`).Scan(&last, &called); err != nil {
		t.Fatal(err)
	}
	if called {
		return last + 1
	}
	return last
}

// handWrite sets the maintenance row's revision directly, as someone at a psql prompt
// would, without touching the sequence.
func handWrite(t *testing.T, ctx context.Context, db *store.DB, revision int64) {
	t.Helper()
	if _, err := db.Pool.Exec(ctx, `UPDATE ops_maintenance SET revision = $1 WHERE id = 1`, revision); err != nil {
		t.Fatal(err)
	}
}

// heldBy records gateway, auth and session as holding revision, as their polls would.
func heldBy(t *testing.T, ctx context.Context, db *store.DB, revision int64) {
	t.Helper()
	var entries []enforcers.Entry
	for _, role := range []servicekey.Role{servicekey.RoleGateway, servicekey.RoleAuth, servicekey.RoleSession} {
		entries = append(entries, enforcers.Entry{Role: role, Instance: "store-rev-" + string(role),
			HeldRevision: revision, LastSeen: seenAt})
	}
	if err := db.WriteEnforcers(ctx, entries); err != nil {
		t.Fatalf("WriteEnforcers: %v", err)
	}
}

// revisionDB is the test database with the maintenance record off and this file's
// enforcer rows gone, before and after.
func revisionDB(t *testing.T) (*store.DB, context.Context) {
	t.Helper()
	db, ctx := testdb.Open(t)
	reset := func() {
		bg := context.Background()
		_, _ = db.Pool.Exec(bg, `DELETE FROM ops_enforcer_seen WHERE instance LIKE 'store-rev-%'`)
		_, _ = db.Pool.Exec(bg, `UPDATE ops_maintenance SET mode = 'off', block_login = false,
			starts_at = NULL, ends_at = NULL, exempt_classes = '{}', title = '{}', message = '{}',
			notice_id = NULL, updated_by = 'system' WHERE id = 1`)
	}
	reset()
	t.Cleanup(reset)
	return db, ctx
}

// The incident: the maintenance row was written by hand at a revision two past the
// sequence, the enforcers fetched it and hold it, and the next save through the API was
// numbered from the sequence alone - below what they hold - so every enforcer refused it
// and the hard window never took effect while the save answered 200. A save must now come
// back above both, and the snapshot must carry it.
func TestASaveAfterAHandWrittenRevisionIsAboveIt(t *testing.T) {
	db, ctx := revisionDB(t)
	next := sequenceNext(t, ctx, db)
	hand := next + 1 // the sequence would hand out next, then next+1: the row is ahead of both
	handWrite(t, ctx, db, hand)
	heldBy(t, ctx, db, hand)

	saved, err := db.WriteMaintenance(ctx, writeFixture())
	if err != nil {
		t.Fatalf("WriteMaintenance: %v", err)
	}
	if saved.Revision <= hand {
		t.Fatalf("the save took revision %d, not above the hand-written %d the enforcers hold", saved.Revision, hand)
	}
	s, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	if s.Revision != saved.Revision || s.Maintenance.Revision != saved.Revision {
		t.Errorf("snapshot revision %d (maintenance %d), want the save's %d", s.Revision, s.Maintenance.Revision, saved.Revision)
	}
	// And the sequence was moved with it, so the revision after is above again.
	if got := sequenceNext(t, ctx, db); got <= saved.Revision {
		t.Errorf("the sequence's next value %d is not above the save's %d", got, saved.Revision)
	}
}

// After the incident's bad save the row said a revision below what the enforcers held:
// nothing stored carries their revision any more, only the enforcer record does. The next
// save must still be above it, or the enforcers keep refusing every save.
func TestASaveIsAboveWhatTheEnforcersHold(t *testing.T) {
	db, ctx := revisionDB(t)
	next := sequenceNext(t, ctx, db)
	held := next + 1
	heldBy(t, ctx, db, held)
	handWrite(t, ctx, db, next) // the bad save's revision, below the held one

	saved, err := db.WriteMaintenance(ctx, writeFixture())
	if err != nil {
		t.Fatalf("WriteMaintenance: %v", err)
	}
	if saved.Revision <= held {
		t.Fatalf("the save took revision %d, not above the %d every enforcer holds", saved.Revision, held)
	}
}

// The update gate and the update cache take their revisions the same way.
func TestEveryRevisionedWriteIsAboveTheFloor(t *testing.T) {
	db, ctx := revisionDB(t)
	t.Cleanup(func() {
		clearGates(t, db, ctx, "cleanup")
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM ops_update_cache WHERE channel = 'dev'`)
	})

	floor := sequenceNext(t, ctx, db) + 3
	handWrite(t, ctx, db, floor)
	gate, err := db.WriteUpdateGate(ctx, store.UpdateGateWrite{Gates: encodedGates(t, gateFixture()),
		ActorID: "staff-7", ActorName: "Ada Operator", Reason: "revision floor"})
	if err != nil {
		t.Fatalf("WriteUpdateGate: %v", err)
	}
	if gate.Revision <= floor {
		t.Errorf("update gate revision %d is not above the stored %d", gate.Revision, floor)
	}

	floor = sequenceNext(t, ctx, db) + 3
	heldBy(t, ctx, db, floor)
	row := snapshot.ChannelRow{Channel: "dev", ReleaseID: 7, ManifestETag: `"rev"`, MinClientVersion: "1.0.0"}
	if err := db.WriteUpdateCache(ctx, row, "poll"); err != nil {
		t.Fatalf("WriteUpdateCache: %v", err)
	}
	cached, ok := cacheRow(t, ctx, db, "dev")
	if !ok || cached.Revision <= floor {
		t.Errorf("update cache row %+v: revision not above the held %d", cached, floor)
	}
	// An unchanged cache write takes no revision at all.
	before := sequenceNext(t, ctx, db)
	if err := db.WriteUpdateCache(ctx, row, "poll"); err != nil {
		t.Fatalf("WriteUpdateCache again: %v", err)
	}
	if again, _ := cacheRow(t, ctx, db, "dev"); again.Revision != cached.Revision {
		t.Errorf("an unchanged cache write moved the revision from %d to %d", cached.Revision, again.Revision)
	}
	if after := sequenceNext(t, ctx, db); after != before {
		t.Errorf("an unchanged cache write moved the sequence from %d to %d", before, after)
	}
}

// Two writers of different rows, both finding the sequence below the floor, must not
// both move it to the same value: two policies would share one revision.
func TestConcurrentWritesAboveTheFloorTakeDistinctRevisions(t *testing.T) {
	db, ctx := revisionDB(t)
	t.Cleanup(func() { clearGates(t, db, ctx, "cleanup") })
	floor := sequenceNext(t, ctx, db) + 5
	heldBy(t, ctx, db, floor)

	const rounds = 8
	revs := make(chan int64, 2*rounds)
	errs := make(chan error, 2*rounds)
	var wg sync.WaitGroup
	for i := range rounds {
		wg.Add(2)
		go func() {
			defer wg.Done()
			w := writeFixture()
			w.WarnLeadSeconds = 60 + i // a different record each time, so none is a no-op
			m, err := db.WriteMaintenance(ctx, w)
			errs <- err
			revs <- m.Revision
		}()
		go func() {
			defer wg.Done()
			gates := gateFixture()
			gates[0].Message = map[string]string{"en": "round " + string(rune('a'+i))}
			g, err := db.WriteUpdateGate(ctx, store.UpdateGateWrite{Gates: encodedGates(t, gates),
				ActorID: "staff-7", ActorName: "Ada Operator", Reason: "concurrent"})
			errs <- err
			revs <- g.Revision
		}()
	}
	wg.Wait()
	close(revs)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	seen := map[int64]bool{}
	for r := range revs {
		if r <= floor {
			t.Errorf("revision %d is not above the floor %d", r, floor)
		}
		if seen[r] {
			t.Errorf("revision %d was handed out twice", r)
		}
		seen[r] = true
	}
}

// At boot ops moves a sequence that is behind past every stored and held revision, says
// what it found, and leaves a sequence that is ahead alone.
func TestAdvanceRevisionMovesABehindSequence(t *testing.T) {
	db, ctx := revisionDB(t)
	next := sequenceNext(t, ctx, db)
	handWrite(t, ctx, db, next+1)
	heldBy(t, ctx, db, next+3) // an enforcer holds more than any row

	adv, err := db.AdvanceRevision(ctx)
	if err != nil {
		t.Fatalf("AdvanceRevision: %v", err)
	}
	if !adv.Advanced || adv.Next != next || adv.Floor != next+3 {
		t.Fatalf("AdvanceRevision = %+v, want advanced from %d past %d", adv, next, next+3)
	}
	if got := sequenceNext(t, ctx, db); got != next+4 {
		t.Errorf("the sequence's next value is %d, want %d", got, next+4)
	}

	again, err := db.AdvanceRevision(ctx)
	if err != nil {
		t.Fatalf("AdvanceRevision again: %v", err)
	}
	if again.Advanced || again.Next != next+4 {
		t.Errorf("a second AdvanceRevision = %+v, want nothing to do at %d", again, next+4)
	}
}
