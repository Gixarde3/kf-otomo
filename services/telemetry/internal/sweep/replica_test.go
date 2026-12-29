package sweep

// Several copies of the service against one database (design/38-replica-audit.md, risk 4): each
// "copy" here is a Job with its own log root, and with its own pool where locks matter.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/ingest"
	"github.com/otomo-live/otomo/services/telemetry/internal/logstore"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
	"github.com/otomo-live/otomo/services/telemetry/internal/testdb"
)

var longRetention = Retention{Sessions: 90 * 24 * time.Hour, Rollups: 730 * 24 * time.Hour, Devices: 365 * 24 * time.Hour,
	CrashEvents: 60 * 24 * time.Hour, CrashGroups: 365 * 24 * time.Hour}

func dbCopy(t *testing.T, src Source, logs *logstore.Store) (*Job, *rec) {
	t.Helper()
	r := newRec()
	return &Job{DB: src, Logs: logs, Rec: r, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Retention: longRetention}, r
}

func volume(t *testing.T, max int64) *logstore.Store {
	t.Helper()
	logs, err := logstore.New(t.TempDir(), max)
	if err != nil {
		t.Fatal(err)
	}
	return logs
}

var crashN int

// storeLog writes a crash row whose log is on volume (as the upload handler does) and, when logs is not
// nil, the log file there, aged so the orphan sweep's grace period has passed.
func storeLog(t *testing.T, db *store.DB, ctx context.Context, logs *logstore.Store, vol string, at time.Time, size int) uuid.UUID {
	t.Helper()
	crashN++
	r := &ingest.CrashReport{Kind: "exception", Type: fmt.Sprintf("T%d", crashN), Message: "m", Frames: []string{"Game.Foo.Bar()"},
		ClientVersion: "1.0.0", OS: "Windows 11", GPU: "NVIDIA GeForce RTX 3060"}
	js, err := r.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	fp := r.Fingerprint()
	id := uuid.New()
	if logs != nil {
		if err := logs.Put(id, []byte(strings.Repeat("x", size))); err != nil {
			t.Fatal(err)
		}
		chtimes(t, logs, id, time.Now().Add(-2*logstore.TempMaxAge))
	}
	if _, err := db.WriteCrash(ctx, store.CrashWrite{EventID: id, PlayerHMAC: fmt.Sprintf("p%d", crashN), Now: at, Report: r, ReportJSON: js,
		Fingerprint: fp.Fingerprint, Frames: fp.Frames, LogStored: true, LogBytes: size, LogVolume: vol, GroupEventCap: 50}); err != nil {
		t.Fatal(err)
	}
	return id
}

func logState(t *testing.T, db *store.DB, ctx context.Context, id uuid.UUID) (stored bool, vol string) {
	t.Helper()
	var v *string
	if err := db.Pool.QueryRow(ctx, `SELECT log_stored, log_volume FROM crash_event WHERE id = $1::uuid`, id.String()).Scan(&stored, &v); err != nil {
		t.Fatal(err)
	}
	if v != nil {
		vol = *v
	}
	return stored, vol
}

func TestVolumesHaveOneIDPerVolume(t *testing.T) {
	root := t.TempDir()
	a, err := logstore.New(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	b, err := logstore.New(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	other := volume(t, 1<<20)
	if a.VolumeID() == "" || a.VolumeID() != b.VolumeID() {
		t.Errorf("copies sharing a volume read ids %q and %q", a.VolumeID(), b.VolumeID())
	}
	if other.VolumeID() == a.VolumeID() {
		t.Error("two volumes have the same id")
	}
	// Copies starting together on a fresh shared volume agree on one id.
	fresh := t.TempDir()
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := logstore.New(fresh, 1<<20)
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = s.VolumeID()
		}(i)
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("concurrent first starts minted different ids: %v", ids)
		}
	}
}

// The globally oldest logs are on volume B; volume A is the one over its cap. A's pass must evict
// only its own logs, never mark B's removed, and leave a legacy row (no volume recorded) whose file
// it cannot see alone. B's pass then keeps every one of its files and adopts the legacy row.
func TestEvictionOnOneVolumeNeverRemovesAnothersLogs(t *testing.T) {
	db, ctx := testdb.Open(t)
	volA, volB := volume(t, 1000), volume(t, 1<<20)
	base := time.Now().Add(-48 * time.Hour)

	legacy := storeLog(t, db, ctx, volB, "", base, 10) // written by the previous release, file on B
	var onB []uuid.UUID
	for i := 0; i < 3; i++ {
		onB = append(onB, storeLog(t, db, ctx, volB, volB.VolumeID(), base.Add(time.Duration(i+1)*time.Minute), 10))
	}
	var onA []uuid.UUID
	for i := 0; i < 4; i++ { // 4 x 250 = 1000: under A's cap, over its 900-byte high-water mark
		onA = append(onA, storeLog(t, db, ctx, volA, volA.VolumeID(), base.Add(time.Duration(i+10)*time.Minute), 250))
	}

	jobA, rA := dbCopy(t, db, volA)
	jobA.Once(ctx)
	if volA.Used() > volA.HighWater() {
		t.Errorf("A still holds %d bytes", volA.Used())
	}
	if stored, _ := logState(t, db, ctx, onA[0]); stored || exists(volA, onA[0]) {
		t.Errorf("A's oldest log was not evicted (stored=%v)", stored)
	}
	for _, id := range onA[1:] {
		if stored, _ := logState(t, db, ctx, id); !stored || !exists(volA, id) {
			t.Errorf("a newer log on A was evicted")
		}
	}
	for _, id := range append([]uuid.UUID{legacy}, onB...) {
		if stored, _ := logState(t, db, ctx, id); !stored {
			t.Errorf("A marked %s removed although its log is on B", id)
		}
		if !exists(volB, id) {
			t.Errorf("B's log %s is gone", id)
		}
	}
	if _, vol := logState(t, db, ctx, legacy); vol != "" {
		t.Errorf("A adopted a legacy row whose file it cannot see (%q)", vol)
	}
	if rA.deleted["log_evicted"] != 1 || rA.errs["log_evict"] != 0 {
		t.Errorf("A recorded %v, errors %v", rA.deleted, rA.errs)
	}

	jobB, rB := dbCopy(t, db, volB)
	jobB.Once(ctx)
	for _, id := range append([]uuid.UUID{legacy}, onB...) {
		if !exists(volB, id) {
			t.Errorf("B's own sweep removed its log %s", id)
		}
	}
	if _, vol := logState(t, db, ctx, legacy); vol != volB.VolumeID() {
		t.Errorf("B did not adopt the legacy row whose file it holds (%q)", vol)
	}
	if rB.deleted["log_orphans"] != 0 || rB.deleted["log_evicted"] != 0 {
		t.Errorf("B deleted %v", rB.deleted)
	}
}

// The orphan sweep deletes a file only when the database no longer claims it and it is older than the
// grace period; a file another volume's row names, or a young file whose row is not committed yet,
// stays.
func TestOrphanSweepKeepsYoungFilesAndFilesTheDatabaseClaims(t *testing.T) {
	db, ctx := testdb.Open(t)
	vol, other := volume(t, 1<<20), volume(t, 1<<20)
	base := time.Now().Add(-48 * time.Hour)

	claimed := storeLog(t, db, ctx, vol, vol.VolumeID(), base, 10)
	claimedElsewhere := storeLog(t, db, ctx, vol, other.VolumeID(), base, 10) // e.g. a restored copy of another volume
	removed := storeLog(t, db, ctx, vol, vol.VolumeID(), base, 10)
	if err := db.MarkLogsRemoved(ctx, []uuid.UUID{removed}); err != nil {
		t.Fatal(err)
	}
	put := func(age time.Duration) uuid.UUID {
		id := uuid.New()
		if err := vol.Put(id, []byte("x")); err != nil {
			t.Fatal(err)
		}
		chtimes(t, vol, id, time.Now().Add(-age))
		return id
	}
	young := put(time.Minute) // an upload whose row is not committed yet
	stale := put(2 * logstore.TempMaxAge)

	j, r := dbCopy(t, db, vol)
	j.Once(ctx)
	for name, id := range map[string]uuid.UUID{"claimed": claimed, "claimed by another volume": claimedElsewhere, "young": young} {
		if !exists(vol, id) {
			t.Errorf("the %s file was deleted", name)
		}
	}
	for name, id := range map[string]uuid.UUID{"marked removed": removed, "stale orphan": stale} {
		if exists(vol, id) {
			t.Errorf("the %s file survived", name)
		}
	}
	if r.deleted["log_orphans"] != 2 {
		t.Errorf("%v", r.deleted)
	}
}

// gate holds the lease holder inside its pass, so the test can run the other copy meanwhile.
type gate struct {
	*store.DB
	entered, release chan struct{}
}

func (g *gate) EnsurePartitions(ctx context.Context, now time.Time) error {
	close(g.entered)
	<-g.release
	return g.DB.EnsurePartitions(ctx, now)
}

func expiredPartitions(t *testing.T, db *store.DB, ctx context.Context) []string {
	t.Helper()
	old := time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC)
	if err := db.EnsurePartitions(ctx, old); err != nil {
		t.Fatal(err)
	}
	return []string{"client_session_y2020m01", "client_session_y2020m02", "client_session_y2020m03"}
}

func partitionExists(t *testing.T, db *store.DB, ctx context.Context, name string) bool {
	t.Helper()
	var n *string
	if err := db.Pool.QueryRow(ctx, `SELECT to_regclass($1)::text`, "public."+name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n != nil
}

// Two copies run a pass at the same moment: only one runs the database half, the other skips it
// cleanly, and the expired partitions are dropped once without an error on either.
func TestConcurrentPassesRunTheDatabaseHalfOnce(t *testing.T) {
	db1, ctx := testdb.Open(t)
	db2, err := store.NewPool(ctx, testdb.URL(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	names := expiredPartitions(t, db1, ctx)

	g := &gate{DB: db1, entered: make(chan struct{}), release: make(chan struct{})}
	job1, r1 := dbCopy(t, g, volume(t, 1<<20))
	job2, r2 := dbCopy(t, db2, volume(t, 1<<20))

	done := make(chan struct{})
	go func() { job1.Once(ctx); close(done) }()
	<-g.entered
	job2.Once(ctx) // copy 1 holds the lease
	close(g.release)
	<-done

	if r1.steps["partitions"] != 1 || r2.steps["partitions"] != 0 {
		t.Errorf("database half ran %d and %d times, want once on the holder", r1.steps["partitions"], r2.steps["partitions"])
	}
	for _, r := range []*rec{r1, r2} {
		if len(r.errs) != 0 {
			t.Errorf("a copy recorded errors: %v", r.errs)
		}
		if r.steps["gauges"] != 1 || r.steps["volume_lease"] != 1 {
			t.Errorf("a copy skipped its own half: %v", r.steps)
		}
	}
	if r1.deleted["session_partitions"] != int64(len(names)) {
		t.Errorf("dropped %d partitions, want %d", r1.deleted["session_partitions"], len(names))
	}
	for _, n := range names {
		if partitionExists(t, db1, ctx, n) {
			t.Errorf("%s survived", n)
		}
	}
}

// Copies that do not take the sweep lease (the previous release, during a rolling deploy) can still
// call DropExpiredPartitions together: neither fails on a partition the other dropped.
func TestConcurrentPartitionDropsDoNotFail(t *testing.T) {
	db1, ctx := testdb.Open(t)
	db2, err := store.NewPool(ctx, testdb.URL(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	for round := 0; round < 5; round++ {
		names := expiredPartitions(t, db1, ctx)
		var wg sync.WaitGroup
		var mu sync.Mutex
		total := 0
		for _, db := range []*store.DB{db1, db2, db1, db2} {
			wg.Add(1)
			go func(db *store.DB) {
				defer wg.Done()
				dropped, err := db.DropExpiredPartitions(ctx, time.Now().AddDate(0, 0, -90))
				if err != nil {
					t.Errorf("drop: %v", err)
				}
				mu.Lock()
				total += len(dropped)
				mu.Unlock()
			}(db)
		}
		wg.Wait()
		if total != len(names) {
			t.Errorf("round %d: %d drops reported, want %d", round, total, len(names))
		}
	}
}

// Two copies on one shared volume: only one runs the file half at a time, and the volume's logs are
// all still there afterwards (they are claimed).
func TestCopiesSharingAVolumeTakeTurnsOnIt(t *testing.T) {
	db1, ctx := testdb.Open(t)
	db2, err := store.NewPool(ctx, testdb.URL(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	root := t.TempDir()
	v1, err := logstore.New(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := logstore.New(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	id := storeLog(t, db1, ctx, v1, v1.VolumeID(), time.Now().Add(-time.Hour), 10)

	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_, _ = db1.TryExclusive(ctx, store.VolumeLockKey(v1.VolumeID()), func(context.Context) {
			close(held)
			<-release
		})
	}()
	<-held
	job2, r2 := dbCopy(t, db2, v2)
	job2.Once(ctx)
	close(release)
	if r2.steps["log_adopt"] != 0 || r2.steps["log_recount"] != 1 {
		t.Errorf("the second copy ran the file half while the volume was held: %v", r2.steps)
	}
	if !exists(v2, id) {
		t.Error("the shared volume lost a claimed log")
	}
}
