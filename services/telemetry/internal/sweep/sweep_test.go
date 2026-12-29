package sweep

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/logstore"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
)

type fakeSource struct {
	ensured       time.Time
	dropCutoff    time.Time
	sessionCutoff time.Time
	rollupCutoff  time.Time
	deviceCutoff  time.Time
	eventCutoff   time.Time
	groupCutoff   time.Time

	eventLogs, groupLogs []uuid.UUID
	known                map[uuid.UUID]bool
	oldest               []uuid.UUID
	marked               []uuid.UUID
	failDrop             bool
}

func (f *fakeSource) EnsurePartitions(_ context.Context, now time.Time) error {
	f.ensured = now
	return nil
}
func (f *fakeSource) DropExpiredPartitions(_ context.Context, c time.Time) ([]string, error) {
	f.dropCutoff = c
	if f.failDrop {
		return nil, errors.New("locked")
	}
	return []string{"client_session_y2026m01"}, nil
}
func (f *fakeSource) DeleteSessionsBefore(_ context.Context, c time.Time) (int64, error) {
	f.sessionCutoff = c
	return 2, nil
}
func (f *fakeSource) DeleteRollupsBefore(_ context.Context, c time.Time) (int64, error) {
	f.rollupCutoff = c
	return 3, nil
}
func (f *fakeSource) DeleteDevicesBefore(_ context.Context, c time.Time) (int64, error) {
	f.deviceCutoff = c
	return 1, nil
}
func (f *fakeSource) DeleteCrashEventsBefore(_ context.Context, c time.Time) (int64, []uuid.UUID, error) {
	f.eventCutoff = c
	return int64(len(f.eventLogs)), f.eventLogs, nil
}
func (f *fakeSource) DeleteStaleGroups(_ context.Context, c time.Time) (int64, []uuid.UUID, error) {
	f.groupCutoff = c
	return 1, f.groupLogs, nil
}
func (f *fakeSource) LogEvents(context.Context) (map[uuid.UUID]bool, error)         { return f.known, nil }
func (f *fakeSource) AdoptLogs(context.Context, string, []uuid.UUID) (int64, error) { return 0, nil }
func (f *fakeSource) TryExclusive(ctx context.Context, _ int64, fn func(context.Context)) (bool, error) {
	fn(ctx)
	return true, nil
}
func (f *fakeSource) OldestLogEvents(_ context.Context, _ string, n int) ([]uuid.UUID, error) {
	if n > len(f.oldest) {
		n = len(f.oldest)
	}
	out := f.oldest[:n]
	f.oldest = f.oldest[n:]
	return out, nil
}
func (f *fakeSource) MarkLogsRemoved(_ context.Context, ids []uuid.UUID) error {
	f.marked = append(f.marked, ids...)
	return nil
}
func (f *fakeSource) Gauges(context.Context) (store.Gauges, error) {
	return store.Gauges{OpenGroups: 4}, nil
}

type rec struct {
	deleted map[string]int64
	steps   map[string]int
	errs    map[string]int
	gauges  store.Gauges
	bytes   int64
}

func newRec() *rec {
	return &rec{deleted: map[string]int64{}, steps: map[string]int{}, errs: map[string]int{}}
}
func (r *rec) Deleted(table string, n int64) {
	if n > 0 {
		r.deleted[table] += n
	}
}
func (r *rec) Step(step string, err error) {
	r.steps[step]++
	if err != nil {
		r.errs[step]++
	}
}
func (r *rec) Finished(_ time.Time, g store.Gauges, _ bool, b int64) { r.gauges, r.bytes = g, b }

func job(t *testing.T, src *fakeSource, max int64) (*Job, *logstore.Store, *rec) {
	t.Helper()
	logs, err := logstore.New(t.TempDir(), max)
	if err != nil {
		t.Fatal(err)
	}
	r := newRec()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	return &Job{
		DB: src, Logs: logs, Rec: r, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now },
		Retention: Retention{Sessions: 90 * 24 * time.Hour, Rollups: 730 * 24 * time.Hour, Devices: 365 * 24 * time.Hour, CrashEvents: 60 * 24 * time.Hour, CrashGroups: 365 * 24 * time.Hour},
	}, logs, r
}

func TestPassAppliesEachRetentionWindow(t *testing.T) {
	src := &fakeSource{known: map[uuid.UUID]bool{}}
	j, _, r := job(t, src, 1<<20)
	j.Once(context.Background())
	now := j.Now()
	want := map[string]time.Time{
		"sessions": now.AddDate(0, 0, -90), "drop": now.AddDate(0, 0, -90), "rollups": now.AddDate(0, 0, -730),
		"devices": now.AddDate(0, 0, -365), "events": now.AddDate(0, 0, -60), "groups": now.AddDate(0, 0, -365),
	}
	got := map[string]time.Time{
		"sessions": src.sessionCutoff, "drop": src.dropCutoff, "rollups": src.rollupCutoff,
		"devices": src.deviceCutoff, "events": src.eventCutoff, "groups": src.groupCutoff,
	}
	for k, w := range want {
		if !got[k].Equal(w) {
			t.Errorf("%s cutoff %v, want %v", k, got[k], w)
		}
	}
	if !src.ensured.Equal(now) {
		t.Error("partitions were not ensured")
	}
	if r.deleted["client_session"] != 2 || r.deleted["session_partitions"] != 1 || r.deleted["rollups"] != 3 {
		t.Errorf("recorded %v", r.deleted)
	}
	if r.gauges.OpenGroups != 4 {
		t.Error("gauges not reported")
	}
}

func TestAFailingStepDoesNotStopTheRest(t *testing.T) {
	src := &fakeSource{known: map[uuid.UUID]bool{}, failDrop: true}
	j, _, r := job(t, src, 1<<20)
	j.Once(context.Background())
	if r.errs["drop_partitions"] != 1 {
		t.Errorf("the failure was not recorded: %v", r.errs)
	}
	if r.deleted["client_session"] != 2 || r.steps["delete_crash_groups"] != 1 || r.steps["gauges"] != 1 {
		t.Errorf("later steps did not run: %v %v", r.deleted, r.steps)
	}
}

func TestExpiredEventsAndGroupsTakeTheirLogFilesWithThem(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	src := &fakeSource{known: map[uuid.UUID]bool{}, eventLogs: []uuid.UUID{a}, groupLogs: []uuid.UUID{b}}
	j, logs, _ := job(t, src, 1<<20)
	_ = logs.Put(a, []byte("aaa"))
	_ = logs.Put(b, []byte("bbbb"))
	j.Once(context.Background())
	for _, id := range []uuid.UUID{a, b} {
		if exists(logs, id) {
			t.Errorf("log %s survived its event", id)
		}
	}
}

func TestOrphanFilesAreSweptButFreshOnesAreSpared(t *testing.T) {
	kept, orphan, fresh := uuid.New(), uuid.New(), uuid.New()
	src := &fakeSource{known: map[uuid.UUID]bool{kept: true}}
	j, logs, r := job(t, src, 1<<20)
	for _, id := range []uuid.UUID{kept, orphan, fresh} {
		_ = logs.Put(id, []byte("x"))
	}
	// The orphan and the kept file are old; the fresh one may belong to an upload whose row is not committed yet.
	old := j.Now().Add(-2 * logstore.TempMaxAge)
	for _, id := range []uuid.UUID{kept, orphan} {
		chtimes(t, logs, id, old)
	}
	chtimes(t, logs, fresh, j.Now())
	j.Once(context.Background())
	if exists(logs, orphan) {
		t.Error("an orphan survived")
	}
	for _, id := range []uuid.UUID{kept, fresh} {
		if !exists(logs, id) {
			t.Errorf("%s was removed", id)
		}
	}
	if r.deleted["log_orphans"] != 1 {
		t.Errorf("%v", r.deleted)
	}
}

func exists(s *logstore.Store, id uuid.UUID) bool {
	f, _, err := s.Open(id)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

func chtimes(t *testing.T, logs *logstore.Store, id uuid.UUID, at time.Time) {
	t.Helper()
	f, _, err := logs.Open(id)
	if err != nil {
		t.Fatal(err)
	}
	name := f.Name()
	f.Close()
	if err := os.Chtimes(name, at, at); err != nil {
		t.Fatal(err)
	}
}

// The volume is evicted down to its high-water mark (90% of the cap), not merely kept under the cap: a store
// that sits at its cap refuses every new log until retention frees space.
func TestOverTheHighWaterMarkEvictsTheOldestLogsAndKeepsTheReports(t *testing.T) {
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	known := map[uuid.UUID]bool{}
	for _, id := range ids {
		known[id] = true
	}
	src := &fakeSource{known: known, oldest: append([]uuid.UUID(nil), ids...)}

	// Four 250-byte logs exactly fill a 1000-byte cap: under the cap, over the 900-byte high-water mark.
	logs, err := logstore.New(t.TempDir(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if logs.HighWater() != 900 {
		t.Fatalf("high water %d, want 900", logs.HighWater())
	}
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for _, id := range ids {
		if err := logs.Put(id, []byte(strings.Repeat("x", 250))); err != nil {
			t.Fatal(err)
		}
		chtimes(t, logs, id, now.Add(-3*time.Hour))
	}
	if logs.Used() != 1000 {
		t.Fatalf("used %d", logs.Used())
	}
	r := newRec()
	j := &Job{DB: src, Logs: logs, Rec: r, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now },
		Retention: Retention{Sessions: time.Hour, Rollups: time.Hour, Devices: time.Hour, CrashEvents: time.Hour, CrashGroups: time.Hour}}
	j.Once(context.Background())

	if logs.Used() > 900 {
		t.Errorf("still %d bytes, over the high-water mark 900", logs.Used())
	}
	if len(src.marked) != 1 || src.marked[0] != ids[0] {
		t.Errorf("marked %v, want exactly the oldest (one log is enough to get under 900)", src.marked)
	}
	if r.deleted["log_evicted"] != 1 {
		t.Errorf("%v", r.deleted)
	}
	for _, id := range ids[1:] {
		if !exists(logs, id) {
			t.Errorf("a newer log was evicted")
		}
	}
	// A new 250-byte log now fits under the cap without anyone refusing it.
	if err := logs.Put(uuid.New(), []byte(strings.Repeat("y", 250))); err != nil {
		t.Errorf("a new log was refused after eviction: %v", err)
	}
}
