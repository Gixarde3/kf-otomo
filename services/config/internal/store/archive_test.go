package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// These run against a real Postgres like the rest of the store tests: the row lock, the
// check constraint and the audit row in the same transaction are properties of the
// database.

func countActionAudit(t *testing.T, db *store.DB, name, action string) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_log WHERE target = $1 AND action = $2`, name, action).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	return n
}

func listedNames(t *testing.T, db *store.DB, includeArchived bool) map[string]store.Namespace {
	t.Helper()
	list, err := db.ListNamespaces(context.Background(), includeArchived)
	if err != nil {
		t.Fatalf("ListNamespaces: %v", err)
	}
	out := map[string]store.Namespace{}
	for _, ns := range list {
		out[ns.Name] = ns
	}
	return out
}

// TestArchiveUnarchiveCycle: archive records who, when and why, is idempotent (one audit
// row however often it is called), hides the namespace from the default list, and
// unarchive clears every column.
func TestArchiveUnarchiveCycle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.archive")

	ns, changed, err := db.ArchiveNamespace(ctx, name, "sample data", actor)
	if err != nil || !changed {
		t.Fatalf("ArchiveNamespace = changed %v, err %v", changed, err)
	}
	if ns.ArchivedAt == nil || ns.ArchivedByName != actor.ActorName || ns.ArchiveReason != "sample data" {
		t.Errorf("archived namespace = %+v", ns)
	}

	again, changed, err := db.ArchiveNamespace(ctx, name, "different reason", actor)
	if err != nil || changed {
		t.Fatalf("second ArchiveNamespace = changed %v, err %v; want no-op", changed, err)
	}
	if again.ArchiveReason != "sample data" || !again.ArchivedAt.Equal(*ns.ArchivedAt) {
		t.Errorf("second archive changed the record: %+v", again)
	}
	if n := countActionAudit(t, db, name, "namespace.archive"); n != 1 {
		t.Errorf("%d namespace.archive audit rows, want 1", n)
	}

	if _, ok := listedNames(t, db, false)[name]; ok {
		t.Error("default list shows the archived namespace")
	}
	if got, ok := listedNames(t, db, true)[name]; !ok || got.ArchivedAt == nil {
		t.Errorf("include-archived list = %+v, %v; want the archived namespace", got, ok)
	}
	if archived, err := db.NamespaceArchived(ctx, name); err != nil || !archived {
		t.Errorf("NamespaceArchived = %v, %v", archived, err)
	}

	back, changed, err := db.UnarchiveNamespace(ctx, name, "", actor)
	if err != nil || !changed {
		t.Fatalf("UnarchiveNamespace = changed %v, err %v", changed, err)
	}
	if back.ArchivedAt != nil || back.ArchivedByName != "" || back.ArchiveReason != "" {
		t.Errorf("unarchived namespace still carries archive state: %+v", back)
	}
	if _, changed, err := db.UnarchiveNamespace(ctx, name, "", actor); err != nil || changed {
		t.Errorf("second UnarchiveNamespace = changed %v, err %v; want no-op", changed, err)
	}
	if n := countActionAudit(t, db, name, "namespace.unarchive"); n != 1 {
		t.Errorf("%d namespace.unarchive audit rows, want 1", n)
	}
	if _, ok := listedNames(t, db, false)[name]; !ok {
		t.Error("default list hides the namespace after unarchive")
	}
}

func TestArchiveUnknownNamespace(t *testing.T) {
	db := testDB(t)
	actor := store.Entry{ActorID: "a", ActorName: "A"}
	if _, _, err := db.ArchiveNamespace(context.Background(), uniqueName("test.nope"), "", actor); !errors.Is(err, store.ErrNamespaceNotFound) {
		t.Errorf("archive unknown = %v, want ErrNamespaceNotFound", err)
	}
	if _, _, err := db.UnarchiveNamespace(context.Background(), uniqueName("test.nope"), "", actor); !errors.Is(err, store.ErrNamespaceNotFound) {
		t.Errorf("unarchive unknown = %v, want ErrNamespaceNotFound", err)
	}
}

// TestArchivedNamespaceRefusesWrites: every write that would change what the namespace
// says is refused, reads still work, the name cannot be re-created, and unarchive restores
// writes.
func TestArchivedNamespaceRefusesWrites(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	name, actor, version := publishFixture(t, db, blobs, "test.archive_writes")
	if _, _, err := db.ArchiveNamespace(ctx, name, "", actor); err != nil {
		t.Fatalf("ArchiveNamespace: %v", err)
	}
	draft, err := db.Draft(ctx, name)
	if err != nil {
		t.Fatalf("Draft on archived: %v", err)
	}
	schemaNow, err := db.LatestSchema(ctx, name)
	if err != nil {
		t.Fatalf("LatestSchema on archived: %v", err)
	}

	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, store.ErrNamespaceArchived) {
			t.Errorf("%s = %v, want ErrNamespaceArchived", what, err)
		}
	}
	_, err = db.SaveDraft(ctx, name, []byte(`{"level":2}`), draft.Revision, actor)
	refused("SaveDraft", err)
	_, err = db.ApplyDraftChanges(ctx, name, changeSet(t, draft.Revision,
		`{"op":"set","path":["level"],"was":1,"value":2}`), actor)
	refused("ApplyDraftChanges", err)
	_, err = db.CreateVersion(ctx, name, draft.Revision, "m", actor, variantPrepare(blobs))
	refused("CreateVersion", err)
	_, err = db.ReplaceSchema(ctx, name, []byte(`{"type":"object"}`), nil, actor)
	refused("ReplaceSchema", err)
	_, err = db.ApplySchemaChanges(ctx, name, schemaChangeSet(t, schemaNow.SchemaVersion,
		`{"op":"add","path":["properties"],"value":{}}`), nil, actor)
	refused("ApplySchemaChanges", err)

	after, _ := db.Draft(ctx, name)
	if after.Revision != draft.Revision {
		t.Errorf("draft revision moved to %d on refused writes, want %d", after.Revision, draft.Revision)
	}

	// Existing versions still resolve, and the name stays taken.
	if _, err := db.GetVersion(ctx, name, version); err != nil {
		t.Errorf("GetVersion on archived: %v", err)
	}
	if _, err := db.CreateNamespace(ctx, name, "client", "", actor); !errors.Is(err, store.ErrNamespaceExists) {
		t.Errorf("CreateNamespace over an archived name = %v, want ErrNamespaceExists", err)
	}

	if _, _, err := db.UnarchiveNamespace(ctx, name, "", actor); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveDraft(ctx, name, []byte(`{"level":2}`), draft.Revision, actor); err != nil {
		t.Errorf("SaveDraft after unarchive: %v", err)
	}
}

// TestPublishExcludesArchivedButPastReleasesResolve: a release naming an archived
// namespace is refused and writes nothing; a release made before the archive keeps its
// manifest; the gate-only republish (KeepArchived) still works for a head that carries it.
func TestPublishExcludesArchivedButPastReleasesResolve(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	lockChannel(t, db, "dev")
	original := channelHead(t, db, "dev")
	t.Cleanup(func() { restoreChannelHead(t, db, "dev", original) })

	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	name, actor, version := publishFixture(t, db, blobs, "test.archive_publish")
	req := store.PublishRequest{
		BaseReleaseID:    original,
		Versions:         []store.PublishVersion{{Namespace: name, Version: version}},
		AssetSHA256:      []string{},
		MinClientVersion: "1.0.0",
		Message:          "before",
	}
	past, err := db.Publish(ctx, "dev", req, actor, blobs)
	if err != nil {
		t.Fatalf("Publish before archive: %v", err)
	}
	if _, _, err := db.ArchiveNamespace(ctx, name, "", actor); err != nil {
		t.Fatal(err)
	}

	req.BaseReleaseID, req.Message = past.ReleaseID, "after"
	before := countChannelReleases(t, db, "dev")
	_, err = db.Publish(ctx, "dev", req, actor, blobs)
	var target *store.ArchivedTargetError
	if !errors.As(err, &target) || target.Namespace != name || !errors.Is(err, store.ErrNamespaceArchived) {
		t.Fatalf("Publish with an archived namespace = %v, want ArchivedTargetError", err)
	}
	if n := countChannelReleases(t, db, "dev"); n != before {
		t.Errorf("%d releases after a refused publish, want %d", n, before)
	}
	if got := channelHead(t, db, "dev"); got != past.ReleaseID {
		t.Errorf("head = %d, want unchanged %d", got, past.ReleaseID)
	}

	// The past release is intact and its version still resolves.
	if _, err := db.GetVersion(ctx, name, version); err != nil {
		t.Errorf("GetVersion for a past release: %v", err)
	}

	req.KeepArchived, req.Message = true, "gate fix"
	if _, err := db.Publish(ctx, "dev", req, actor, blobs); err != nil {
		t.Errorf("republish of the head's own content with KeepArchived: %v", err)
	}

	// A release that leaves the archived namespace out is fine.
	head := channelHead(t, db, "dev")
	if _, err := db.Publish(ctx, "dev", store.PublishRequest{
		BaseReleaseID: head, Versions: []store.PublishVersion{}, AssetSHA256: []string{},
		MinClientVersion: "1.0.0", Message: "without it",
	}, actor, blobs); err != nil {
		t.Errorf("Publish without the archived namespace: %v", err)
	}
}

// waitBlocked fails the test if done completes within a short window: the call under test
// is expected to be waiting on a row lock.
func waitBlocked(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("call finished (%v) while it should be blocked on the row lock", err)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestPublishWaitsForAnInFlightArchive is the deterministic half of the publish/archive
// race: an archive that has taken the namespace row (uncommitted) makes Publish wait for
// it rather than read the old state, and once the archive commits the publish is refused.
func TestPublishWaitsForAnInFlightArchive(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	lockChannel(t, db, "dev")
	original := channelHead(t, db, "dev")
	t.Cleanup(func() { restoreChannelHead(t, db, "dev", original) })

	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	name, actor, version := publishFixture(t, db, blobs, "test.archive_wait")

	// The "archive": the same row lock and update ArchiveNamespace performs, held open.
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`UPDATE config_namespace SET archived_at = now(), archived_by = 'x', archived_by_name = 'x'
		  WHERE name = $1`, name); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := db.Publish(ctx, "dev", store.PublishRequest{
			BaseReleaseID:    original,
			Versions:         []store.PublishVersion{{Namespace: name, Version: version}},
			AssetSHA256:      []string{},
			MinClientVersion: "1.0.0",
			Message:          "racing",
		}, actor, blobs)
		done <- err
	}()
	waitBlocked(t, done)

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, store.ErrNamespaceArchived) {
		t.Fatalf("Publish after the archive committed = %v, want ErrNamespaceArchived", err)
	}
	if got := channelHead(t, db, "dev"); got != original {
		t.Errorf("head moved to %d on a refused publish", got)
	}
}

// TestArchiveWaitsForAnInFlightPublish is the other order: while a publish holds the
// namespace (it has read it unarchived and not yet committed), the archive cannot commit,
// so no release can end up containing a namespace archived before it committed.
func TestArchiveWaitsForAnInFlightPublish(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	name, actor := createTestNamespace(t, db, "test.archive_wait2")

	// What Publish does to the row, held open.
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var archived bool
	if err := tx.QueryRow(ctx,
		`SELECT archived_at IS NOT NULL FROM config_namespace WHERE name = $1 FOR SHARE`, name).Scan(&archived); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := db.ArchiveNamespace(ctx, name, "", actor)
		done <- err
	}()
	waitBlocked(t, done)

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("ArchiveNamespace after the publish committed: %v", err)
	}
}

// TestPublishVersusArchiveNeverLeaksAnArchivedNamespace races the real calls behind a
// barrier. Invariant: if the publish succeeded, the archive ran entirely after it. The
// audit ids prove the order (both rows are inserted inside their transactions, and the
// archive cannot get past the row lock until the publish has committed), so an archive
// whose audit row precedes the successful publish's is a release that contains a
// namespace archived before it committed.
func TestPublishVersusArchiveNeverLeaksAnArchivedNamespace(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	lockChannel(t, db, "dev")
	original := channelHead(t, db, "dev")
	t.Cleanup(func() { restoreChannelHead(t, db, "dev", original) })

	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	published, refused := 0, 0
	for i := 0; i < 30; i++ {
		// Stagger the archive across the publish's whole duration so both orders happen.
		delay := time.Duration(i) * 40 * time.Microsecond
		name, actor, version := publishFixture(t, db, blobs, "test.archive_race")
		head := channelHead(t, db, "dev")

		start := make(chan struct{})
		var wg sync.WaitGroup
		var pubErr, archErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, pubErr = db.Publish(ctx, "dev", store.PublishRequest{
				BaseReleaseID:    head,
				Versions:         []store.PublishVersion{{Namespace: name, Version: version}},
				AssetSHA256:      []string{},
				MinClientVersion: "1.0.0",
				Message:          "race",
			}, actor, blobs)
		}()
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(delay)
			_, _, archErr = db.ArchiveNamespace(ctx, name, "", actor)
		}()
		close(start)
		wg.Wait()

		if archErr != nil {
			t.Fatalf("archive: %v", archErr)
		}
		var archiveID int64
		if err := db.Pool.QueryRow(ctx,
			`SELECT id FROM audit_log WHERE target = $1 AND action = 'namespace.archive'`, name).Scan(&archiveID); err != nil {
			t.Fatalf("archive audit row: %v", err)
		}

		if pubErr != nil {
			if !errors.Is(pubErr, store.ErrNamespaceArchived) {
				t.Fatalf("publish failed with %v, want success or ErrNamespaceArchived", pubErr)
			}
			refused++
			continue
		}
		published++
		var publishID int64
		if err := db.Pool.QueryRow(ctx,
			`SELECT max(id) FROM audit_log WHERE action = 'release.publish' AND actor_id = $1`, actor.ActorID).Scan(&publishID); err != nil {
			t.Fatalf("publish audit row: %v", err)
		}
		if archiveID < publishID {
			t.Fatalf("iteration %d: the archive (audit %d) committed before the publish (audit %d) that includes %s",
				i, archiveID, publishID, name)
		}
	}
	t.Logf("publish won %d times, was refused %d times", published, refused)
}

// promoteFixture publishes two namespaces to dev and returns them with the staging head.
func promoteFixture(t *testing.T, db *store.DB, blobs *blob.Store) (archivedNS, otherNS string, actor store.Entry, devHead, stagingHead int64) {
	t.Helper()
	ctx := context.Background()
	archivedNS, actor, v1 := publishFixture(t, db, blobs, "test.promote_arch")
	otherNS, _, v2 := publishFixture(t, db, blobs, "test.promote_other")
	rel, err := db.Publish(ctx, "dev", store.PublishRequest{
		BaseReleaseID: channelHead(t, db, "dev"),
		Versions: []store.PublishVersion{
			{Namespace: archivedNS, Version: v1}, {Namespace: otherNS, Version: v2},
		},
		AssetSHA256: []string{}, MinClientVersion: "1.0.0", Message: "both",
	}, actor, blobs)
	if err != nil {
		t.Fatalf("Publish to dev: %v", err)
	}
	return archivedNS, otherNS, actor, rel.ReleaseID, channelHead(t, db, "staging")
}

func manifestNames(t *testing.T, raw []byte) []string {
	t.Helper()
	var m struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range m.Config {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestPromoteLeavesOutArchivedNamespaces: an archived namespace is not copied into the
// promoted release, the call says which it skipped (result and audit), and the source
// release is untouched.
func TestPromoteLeavesOutArchivedNamespaces(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	lockChannel(t, db, "dev")
	lockChannel(t, db, "staging")
	origDev, origStaging := channelHead(t, db, "dev"), channelHead(t, db, "staging")
	t.Cleanup(func() {
		restoreChannelHead(t, db, "dev", origDev)
		restoreChannelHead(t, db, "staging", origStaging)
	})
	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	archivedNS, otherNS, actor, devHead, stagingHead := promoteFixture(t, db, blobs)
	if _, _, err := db.ArchiveNamespace(ctx, archivedNS, "", actor); err != nil {
		t.Fatal(err)
	}

	rel, err := db.Promote(ctx, "staging", "dev", stagingHead, "", actor)
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if got := manifestNames(t, rel.Manifest); contains(got, archivedNS) || !contains(got, otherNS) {
		t.Errorf("promoted manifest namespaces = %v, want %s without %s", got, otherNS, archivedNS)
	}
	if len(rel.SkippedArchived) != 1 || rel.SkippedArchived[0] != archivedNS {
		t.Errorf("SkippedArchived = %v, want [%s]", rel.SkippedArchived, archivedNS)
	}

	var details []byte
	if err := db.Pool.QueryRow(ctx,
		`SELECT details FROM audit_log WHERE action = 'release.promote' AND target = 'staging' ORDER BY id DESC LIMIT 1`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	var d struct {
		Skipped []string `json:"skipped_archived"`
	}
	if err := json.Unmarshal(details, &d); err != nil || len(d.Skipped) != 1 || d.Skipped[0] != archivedNS {
		t.Errorf("audit details = %s, want skipped_archived [%s]", details, archivedNS)
	}

	// The source is a past release: still whole.
	var src []byte
	if err := db.Pool.QueryRow(ctx, `SELECT manifest FROM release WHERE release_id = $1`, devHead).Scan(&src); err != nil {
		t.Fatal(err)
	}
	if !contains(manifestNames(t, src), archivedNS) {
		t.Error("the source release lost the archived namespace")
	}
}

// TestPromoteDropsArchivedNamespaceFromATargetThatStillHasIt: the target head already
// carries the namespace (promoted before it was archived). The next promote must still
// produce a release without it rather than answer "no changes".
func TestPromoteDropsArchivedNamespaceFromATargetThatStillHasIt(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	lockChannel(t, db, "dev")
	lockChannel(t, db, "staging")
	origDev, origStaging := channelHead(t, db, "dev"), channelHead(t, db, "staging")
	t.Cleanup(func() {
		restoreChannelHead(t, db, "dev", origDev)
		restoreChannelHead(t, db, "staging", origStaging)
	})
	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	archivedNS, otherNS, actor, _, stagingHead := promoteFixture(t, db, blobs)

	first, err := db.Promote(ctx, "staging", "dev", stagingHead, "", actor)
	if err != nil {
		t.Fatalf("first Promote: %v", err)
	}
	if !contains(manifestNames(t, first.Manifest), archivedNS) || len(first.SkippedArchived) != 0 {
		t.Fatalf("first promote = %v skipped %v, want it carried", manifestNames(t, first.Manifest), first.SkippedArchived)
	}

	if _, _, err := db.ArchiveNamespace(ctx, archivedNS, "", actor); err != nil {
		t.Fatal(err)
	}
	second, err := db.Promote(ctx, "staging", "dev", first.ReleaseID, "", actor)
	if err != nil {
		t.Fatalf("second Promote = %v, want a release without the archived namespace", err)
	}
	if got := manifestNames(t, second.Manifest); contains(got, archivedNS) || !contains(got, otherNS) {
		t.Errorf("second manifest = %v", got)
	}

	// Nothing left to change: a third promote is the ordinary no-op.
	if _, err := db.Promote(ctx, "staging", "dev", second.ReleaseID, "", actor); !errors.Is(err, store.ErrNoReleaseChanges) {
		t.Errorf("third Promote = %v, want ErrNoReleaseChanges", err)
	}
}
