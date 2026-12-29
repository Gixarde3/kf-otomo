package store_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// The update gate's write against Postgres (OG-9, R25, R6): one document replaced with
// a new revision from the shared sequence, and one audit row carrying the before and
// after images of it.

// gateFixture is two gates on different channels, in the order a person would type them
// rather than the order the store keeps.
func gateFixture() []snapshot.Gate {
	return []snapshot.Gate{
		{
			Channel: "live", Platform: "windows", MinVersion: "1.4.0",
			StoreURL: ptr("https://store.example.com/app?id=7&lang=en"),
			Message:  map[string]string{"en": "Please update to keep playing."},
			Enforce:  true,
		},
		{
			Channel: "dev", Platform: "android", MinVersion: "1.2.0",
			Message: map[string]string{}, Enforce: false,
		},
	}
}

func ptr[T any](v T) *T { return &v }

func encodedGates(t *testing.T, gates []snapshot.Gate) []byte {
	t.Helper()
	raw, err := snapshot.EncodeGates(gates)
	if err != nil {
		t.Fatalf("EncodeGates: %v", err)
	}
	return raw
}

// clearGates leaves the document empty for every other test in the package.
func clearGates(t *testing.T, db *store.DB, ctx context.Context, who string) {
	t.Helper()
	if _, err := db.WriteUpdateGate(ctx, store.UpdateGateWrite{
		Gates: []byte(`[]`), ActorID: who, ActorName: who, Reason: "test cleanup",
	}); err != nil {
		t.Fatalf("clear gates: %v", err)
	}
}

func TestUpdateGateWriteReplacesTheDocumentAndAuditsIt(t *testing.T) {
	db, ctx := testdb.Open(t)
	t.Cleanup(func() { clearGates(t, db, ctx, "cleanup") })

	before, err := db.ReadUpdateGate(ctx)
	if err != nil {
		t.Fatalf("ReadUpdateGate: %v", err)
	}
	if string(before.Gates) != "[]" {
		t.Fatalf("the document starts as %s, want the empty list", before.Gates)
	}

	var auditBefore int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit`).Scan(&auditBefore); err != nil {
		t.Fatal(err)
	}

	after, err := db.WriteUpdateGate(ctx, store.UpdateGateWrite{
		Gates:     encodedGates(t, gateFixture()),
		ActorID:   "staff-7",
		ActorName: "Ada Operator",
		Reason:    "the store build is out",
	})
	if err != nil {
		t.Fatalf("WriteUpdateGate: %v", err)
	}

	if after.Revision <= before.Revision {
		t.Errorf("revision %d did not advance from %d", after.Revision, before.Revision)
	}
	if after.UpdatedBy != "staff-7" {
		t.Errorf("updated_by = %q, want the actor", after.UpdatedBy)
	}
	if after.UpdatedAt.IsZero() || time.Since(after.UpdatedAt) > time.Minute {
		t.Errorf("updated_at = %v, want now", after.UpdatedAt)
	}

	// The stored list is the canonical one: sorted by channel then platform, so the dev
	// gate the operator typed second is stored first and two equal policies are equal
	// bytes.
	gates, err := snapshot.DecodeGates(after.Gates)
	if err != nil {
		t.Fatalf("DecodeGates: %v", err)
	}
	if len(gates) != 2 || gates[0].Channel != "dev" || gates[1].Channel != "live" {
		t.Fatalf("stored order = %+v, want dev then live", gates)
	}
	if gates[1].StoreURL == nil || *gates[1].StoreURL != "https://store.example.com/app?id=7&lang=en" {
		t.Errorf("the store URL lost its & escaping rule: %v", gates[1].StoreURL)
	}
	if !gates[1].Enforce || gates[0].Enforce {
		t.Errorf("the enforcement switch did not survive: %+v", gates)
	}

	var auditAfter int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit`).Scan(&auditAfter); err != nil {
		t.Fatal(err)
	}
	if auditAfter != auditBefore+1 {
		t.Errorf("%d audit rows after one write, want %d", auditAfter, auditBefore+1)
	}

	var action, reason, actor string
	var beforeBody, afterBody []byte
	if err := db.Pool.QueryRow(ctx,
		`SELECT actor_id, action, reason, before, after FROM ops_audit ORDER BY id DESC LIMIT 1`).Scan(
		&actor, &action, &reason, &beforeBody, &afterBody); err != nil {
		t.Fatalf("audit row: %v", err)
	}
	if actor != "staff-7" || action != store.UpdateGateAuditAction || reason != "the store build is out" {
		t.Errorf("audit row = %s %s %q, want staff-7 %s and the reason", actor, action, reason, store.UpdateGateAuditAction)
	}

	// Both images are complete statements of the document, which is what makes the
	// trail readable without a second source: before was the empty list, after holds
	// both gates.
	var parsedBefore, parsedAfter struct {
		Revision int64           `json:"revision"`
		Gates    json.RawMessage `json:"gates"`
	}
	if err := json.Unmarshal(beforeBody, &parsedBefore); err != nil {
		t.Fatalf("before image is not JSON: %v", err)
	}
	if string(parsedBefore.Gates) != "[]" {
		t.Errorf("before image gates = %s, want []", parsedBefore.Gates)
	}
	if err := json.Unmarshal(afterBody, &parsedAfter); err != nil {
		t.Fatalf("after image is not JSON: %v", err)
	}
	// The image's gates are the column's own bytes, which Postgres normalises (keys
	// sorted, a space after each colon), so it is parsed rather than matched.
	var afterGates []struct {
		Platform string `json:"platform"`
		Enforce  bool   `json:"enforce"`
	}
	if err := json.Unmarshal(parsedAfter.Gates, &afterGates); err != nil {
		t.Fatalf("after image gates are not JSON: %v", err)
	}
	if len(afterGates) != 2 || afterGates[0].Platform != "android" || !afterGates[1].Enforce {
		t.Errorf("after image gates = %+v, want both gates with windows enforcing", afterGates)
	}
	if parsedAfter.Revision != after.Revision {
		t.Errorf("after image revision = %d, want %d", parsedAfter.Revision, after.Revision)
	}
}

// TestConcurrentUpdateGateWritesSerialise is R6 under -race: two operators saving at the
// same moment are two revisions, not one lost update, and the row ends on one of them.
func TestConcurrentUpdateGateWritesSerialise(t *testing.T) {
	db, ctx := testdb.Open(t)
	t.Cleanup(func() { clearGates(t, db, ctx, "cleanup") })

	const writers = 4
	revisions := make([]int64, writers)
	errs := make([]error, writers)

	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			gates := []snapshot.Gate{{
				Channel: "live", Platform: "windows",
				MinVersion: "1.4." + string(rune('0'+index)),
				Message:    map[string]string{"en": "Please update."},
			}}
			raw, err := snapshot.EncodeGates(gates)
			if err != nil {
				errs[index] = err
				return
			}
			row, err := db.WriteUpdateGate(ctx, store.UpdateGateWrite{
				Gates: raw, ActorID: "staff-concurrent", ActorName: "Concurrent", Reason: "race",
			})
			errs[index] = err
			revisions[index] = row.Revision
		}(i)
	}
	wg.Wait()

	seen := map[int64]bool{}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
		if revisions[i] == 0 {
			t.Fatalf("writer %d got no revision", i)
		}
		if seen[revisions[i]] {
			t.Errorf("revision %d was handed to two writers", revisions[i])
		}
		seen[revisions[i]] = true
	}

	stored, err := db.ReadUpdateGate(ctx)
	if err != nil {
		t.Fatalf("ReadUpdateGate: %v", err)
	}
	if !seen[stored.Revision] {
		t.Errorf("the stored revision %d is none of the writers'", stored.Revision)
	}
}

// TestTheSnapshotCarriesTheGates is the reason the document is stored at all: the
// enforcers read one body (R58), so a gate that is not in it is a gate nothing enforces.
func TestTheSnapshotCarriesTheGates(t *testing.T) {
	db, ctx := testdb.Open(t)
	t.Cleanup(func() { clearGates(t, db, ctx, "cleanup") })

	if _, err := db.WriteUpdateGate(ctx, store.UpdateGateWrite{
		Gates: encodedGates(t, gateFixture()), ActorID: "staff-7", ActorName: "Ada", Reason: "snapshot",
	}); err != nil {
		t.Fatalf("WriteUpdateGate: %v", err)
	}

	s, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	if len(s.Update.Gates) != 2 {
		t.Fatalf("snapshot carries %d gates, want 2", len(s.Update.Gates))
	}
	if s.Update.Gates[0].Channel != "dev" || s.Update.Gates[1].Platform != "windows" {
		t.Errorf("snapshot gates = %+v, want dev/android then live/windows", s.Update.Gates)
	}

	stored, err := db.ReadUpdateGate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.Revision < stored.Revision {
		t.Errorf("snapshot revision %d is behind the document's %d", s.Revision, stored.Revision)
	}
}

// TestAMissingUpdateGateDocumentIsUnavailable is the schema-was-never-migrated case: it
// must not read as "no gate", because "no gate" is a policy an operator chose.
func TestAMissingUpdateGateDocumentIsUnavailable(t *testing.T) {
	db, ctx := testdb.Open(t)

	if _, err := db.Pool.Exec(ctx, `DELETE FROM ops_update_gate WHERE id = 1`); err != nil {
		t.Fatalf("delete the document: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(ctx,
			`INSERT INTO ops_update_gate (id, gates, revision, updated_by)
			 VALUES (1, '[]', nextval('ops_snapshot_revision'), 'system')`)
	})

	if _, err := db.ReadUpdateGate(ctx); err == nil {
		t.Fatal("a missing document was read as a record")
	}
	if _, err := db.ReadSnapshot(ctx); err == nil {
		t.Fatal("a missing document was assembled into a snapshot")
	}
}

// scratchDB is the test database with an empty update cache, left empty afterwards.
func scratchDB(t *testing.T) (*store.DB, context.Context) {
	t.Helper()
	db, ctx := testdb.Open(t)
	clear := func() { _, _ = db.Pool.Exec(context.Background(), `DELETE FROM ops_update_cache`) }
	clear()
	t.Cleanup(clear)
	return db, ctx
}

func cacheRow(t *testing.T, ctx context.Context, db *store.DB, channel string) (snapshot.ChannelRow, bool) {
	t.Helper()
	rows, err := db.ReadUpdateCache(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Channel == channel {
			return r, true
		}
	}
	return snapshot.ChannelRow{}, false
}

// R6 and R57: a new policy takes the next revision, and the same policy again moves
// nothing, so an equal revision always means equal bytes.
func TestWriteUpdateCacheMovesTheRevisionOnlyOnAChange(t *testing.T) {
	db, ctx := scratchDB(t)
	block := []byte(`{"latest_version":"1.4.2"}`)
	first := snapshot.ChannelRow{Channel: "live", ReleaseID: 42, ManifestETag: `"a"`, MinClientVersion: "1.4.0", ClientUpdate: block}
	if err := db.WriteUpdateCache(ctx, first, "notify"); err != nil {
		t.Fatal(err)
	}
	stored, ok := cacheRow(t, ctx, db, "live")
	if !ok || stored.ReleaseID != 42 || stored.ManifestETag != `"a"` || string(stored.ClientUpdate) == "" {
		t.Fatalf("stored = %+v", stored)
	}

	if err := db.WriteUpdateCache(ctx, first, "poll"); err != nil {
		t.Fatal(err)
	}
	if same, _ := cacheRow(t, ctx, db, "live"); same.Revision != stored.Revision || !same.SyncedAt.Equal(stored.SyncedAt) {
		t.Errorf("a repeated write moved the row: %+v, was %+v", same, stored)
	}

	// A rollback: an earlier release id is still a change.
	back := first
	back.ReleaseID, back.ManifestETag, back.ClientUpdate = 41, `"b"`, nil
	if err := db.WriteUpdateCache(ctx, back, "poll"); err != nil {
		t.Fatal(err)
	}
	after, _ := cacheRow(t, ctx, db, "live")
	if after.Revision <= stored.Revision || after.ReleaseID != 41 || after.ClientUpdate != nil {
		t.Errorf("after the rollback: %+v, was %+v", after, stored)
	}
}

// The body enforcers read says what the release said, under the top-level revision.
func TestACachedPolicyReachesTheSnapshot(t *testing.T) {
	db, ctx := scratchDB(t)
	before, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	row := snapshot.ChannelRow{Channel: "live", ReleaseID: 42, ManifestETag: `"a"`, MinClientVersion: "1.4.0",
		ClientUpdate: []byte(`{"latest_version":"1.4.2"}`)}
	if err := db.WriteUpdateCache(ctx, row, "notify"); err != nil {
		t.Fatal(err)
	}
	s, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.Revision <= before.Revision {
		t.Errorf("revision %d, was %d", s.Revision, before.Revision)
	}
	live, ok := s.Update.Channels["live"]
	if !ok || live.ReleaseID != 42 || live.MinClientVersion != "1.4.0" {
		t.Errorf("live = %+v, %v", live, ok)
	}
}
