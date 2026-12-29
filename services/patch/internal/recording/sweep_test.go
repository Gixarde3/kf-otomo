package recording

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func hexSum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// fakeSweepStore is an in-memory index of digests, with the behaviours the sweeper uses.
type fakeSweepStore struct {
	mu         sync.Mutex
	batches    [][]Removed
	calls      int
	playerCut  *time.Time
	serverCut  *time.Time
	protected  []string
	refs       map[string]bool
	err        error
	tombPruned int
}

func (f *fakeSweepStore) SweepExpired(_ context.Context, pc, sc *time.Time, protected []string, _ int) ([]Removed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.playerCut, f.serverCut, f.protected = pc, sc, protected
	if f.err != nil {
		return nil, f.err
	}
	if f.calls >= len(f.batches) {
		return nil, nil
	}
	f.calls++
	return f.batches[f.calls-1], nil
}

func (f *fakeSweepStore) SHAReferenced(_ context.Context, sha string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refs[sha], nil
}

func (f *fakeSweepStore) ReferencedSHAs(_ context.Context, shas []string) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for _, s := range shas {
		if f.refs[s] {
			out[s] = true
		}
	}
	return out, nil
}

func (f *fakeSweepStore) PruneTombstones(context.Context, time.Time) (int64, error) {
	f.tombPruned++
	return 0, nil
}

func (f *fakeSweepStore) Stats(context.Context) (Stats, error) {
	return Stats{Recordings: 3, Bytes: 9}, nil
}

type fakeObs struct {
	results []string
	removed int
	orphans int
	stats   Stats
}

func (o *fakeObs) SweepPass(result string, removed int) {
	o.results = append(o.results, result)
	o.removed += removed
}
func (o *fakeObs) Orphans(n int)   { o.orphans += n }
func (o *fakeObs) Storage(s Stats) { o.stats = s }

func newBlobs(t *testing.T) *Blobs {
	t.Helper()
	b, err := NewBlobs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func putBlob(t *testing.T, b *Blobs, content string) string {
	t.Helper()
	sha := hexSum(content)
	if _, err := b.Put(context.Background(), strings.NewReader(content), sha, int64(len(content)), 100); err != nil {
		t.Fatal(err)
	}
	return sha
}

func TestSweeperDeletesBytesOnlyWhenUnreferenced(t *testing.T) {
	blobs := newBlobs(t)
	gone, shared := putBlob(t, blobs, "gone"), putBlob(t, blobs, "shared")
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	store := &fakeSweepStore{
		batches: [][]Removed{{{ID: "a", SHA: gone}, {ID: "b", SHA: shared}}},
		refs:    map[string]bool{shared: true},
	}
	obs := &fakeObs{}
	s := &Sweeper{Store: store, Blobs: blobs, Retention: 30 * 24 * time.Hour, Batch: 10, Obs: obs,
		Protected: func() []string { return []string{"curated-1"} }, Now: func() time.Time { return now }}

	n, err := s.Pass(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("Pass = %d, %v", n, err)
	}
	if want := now.Add(-30 * 24 * time.Hour); store.playerCut == nil || !store.playerCut.Equal(want) {
		t.Errorf("player cutoff = %v, want %v", store.playerCut, want)
	}
	if store.serverCut != nil {
		t.Errorf("server recordings were swept with retention off: %v", store.serverCut)
	}
	if len(store.protected) != 1 || store.protected[0] != "curated-1" {
		t.Errorf("protected = %v", store.protected)
	}
	if _, _, err := blobs.Open(gone); err == nil {
		t.Error("an unreferenced blob survived the sweep")
	}
	if f, _, err := blobs.Open(shared); err != nil {
		t.Errorf("a blob another recording names was removed: %v", err)
	} else {
		f.Close()
	}
	if obs.removed != 2 || obs.results[0] != "ok" || obs.stats.Recordings != 3 {
		t.Errorf("observer = %+v", obs)
	}
}

func TestServerRetentionIsSeparateAndOffByDefault(t *testing.T) {
	store := &fakeSweepStore{}
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	s := &Sweeper{Store: store, Retention: 30 * 24 * time.Hour, ServerRetention: 90 * 24 * time.Hour, Now: func() time.Time { return now }}
	if _, err := s.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.serverCut == nil || !store.serverCut.Equal(now.Add(-90*24*time.Hour)) {
		t.Errorf("server cutoff = %v", store.serverCut)
	}
	// With only the server retention set, player recordings are not swept.
	store = &fakeSweepStore{}
	s = &Sweeper{Store: store, ServerRetention: 90 * 24 * time.Hour, Now: func() time.Time { return now }}
	_, _ = s.Pass(context.Background())
	if store.playerCut != nil {
		t.Errorf("player cutoff = %v with player retention off", store.playerCut)
	}
}

// The sweep deletes on a schedule and cannot be undone, so it must not run while it cannot know
// what the curated lists protect (H2): at boot before they load, or when the release database is
// unreachable.
func TestSweeperFailsClosedUntilProtectionIsKnown(t *testing.T) {
	store := &fakeSweepStore{batches: [][]Removed{{{ID: "curated-old", SHA: "x"}}}}
	obs := &fakeObs{}
	ready := false
	s := &Sweeper{Store: store, Retention: time.Hour * 24, Obs: obs, Ready: func() bool { return ready }}

	n, err := s.Pass(context.Background())
	if err != nil || n != 0 || store.calls != 0 {
		t.Fatalf("a pass ran while not ready: n=%d calls=%d err=%v", n, store.calls, err)
	}
	if obs.results[0] != "skipped" || obs.stats.Bytes != 9 {
		t.Errorf("observer = %+v, want a skipped pass that still publishes gauges", obs)
	}

	ready = true
	if n, _ := s.Pass(context.Background()); n != 1 {
		t.Errorf("once ready the pass removed %d, want 1", n)
	}
}

func TestSweeperWithRetentionOffOnlyPublishesGauges(t *testing.T) {
	store := &fakeSweepStore{batches: [][]Removed{{{ID: "a", SHA: "x"}}}}
	obs := &fakeObs{}
	s := &Sweeper{Store: store, Obs: obs}
	if n, err := s.Pass(context.Background()); err != nil || n != 0 || store.calls != 0 {
		t.Errorf("Pass = %d, %v, calls=%d", n, err, store.calls)
	}
	if obs.stats.Bytes != 9 {
		t.Error("gauges not published")
	}
}

func TestSweeperReportsErrors(t *testing.T) {
	obs := &fakeObs{}
	s := &Sweeper{Store: &fakeSweepStore{err: errors.New("db down")}, Retention: 24 * time.Hour, Obs: obs}
	if _, err := s.Pass(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if obs.results[0] != "error" {
		t.Errorf("results = %v", obs.results)
	}
}

func TestSweeperWorksThroughALargeBacklogInBatches(t *testing.T) {
	var batches [][]Removed
	for i := 0; i < 3; i++ {
		batches = append(batches, []Removed{{ID: "x", SHA: "y"}, {ID: "z", SHA: "w"}})
	}
	store := &fakeSweepStore{batches: batches}
	s := &Sweeper{Store: store, Retention: 24 * time.Hour, Batch: 2}
	n, err := s.Pass(context.Background())
	if err != nil || n != 6 {
		t.Errorf("Pass = %d, %v; want 6", n, err)
	}
}

// H1: blob files that no row names are reclaimed after a grace period, and the disk-usage figure
// the disk cap reads sees them until then.
func TestOrphanSweepRemovesUnreferencedOldFilesOnly(t *testing.T) {
	blobs := newBlobs(t)
	orphan, kept, fresh := putBlob(t, blobs, "orphan"), putBlob(t, blobs, "kept"), putBlob(t, blobs, "fresh")
	old := time.Now().Add(-3 * time.Hour)
	for _, sha := range []string{orphan, kept} {
		if err := os.Chtimes(blobs.path(sha), old, old); err != nil {
			t.Fatal(err)
		}
	}
	store := &fakeSweepStore{refs: map[string]bool{kept: true}}
	obs := &fakeObs{}
	s := &Sweeper{Store: store, Blobs: blobs, Obs: obs, OrphanGrace: time.Hour}

	if _, err := s.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := blobs.Open(orphan); err == nil {
		t.Error("an old orphan survived")
	}
	for name, sha := range map[string]string{"referenced": kept, "too new to judge": fresh} {
		f, _, err := blobs.Open(sha)
		if err != nil {
			t.Errorf("%s blob was removed: %v", name, err)
			continue
		}
		f.Close()
	}
	if obs.orphans != 1 {
		t.Errorf("orphans metric = %d, want 1", obs.orphans)
	}
	// The walk measured the volume as it was, orphan included.
	if blobs.DiskBytes() != int64(len("orphan")+len("kept")+len("fresh")) {
		t.Errorf("DiskBytes = %d", blobs.DiskBytes())
	}
	if store.tombPruned != 1 {
		t.Errorf("tombstones pruned %d times", store.tombPruned)
	}
}

// H1: an upload the index then refuses is discarded without ever becoming a blob.
func TestStagedUploadThatIsDiscardedLeavesNothing(t *testing.T) {
	blobs := newBlobs(t)
	content := "refused by the index"
	sha := hexSum(content)
	st, _, err := blobs.Stage(context.Background(), strings.NewReader(content), sha, int64(len(content)), 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := blobs.Open(sha); err == nil {
		t.Fatal("a staged blob is visible before commit")
	}
	st.Discard()
	if files, _ := blobs.Walk(); len(files) != 0 {
		t.Errorf("files after discard: %v", files)
	}
	entries, _ := os.ReadDir(blobs.tmp)
	if len(entries) != 0 {
		t.Errorf("temp files left: %d", len(entries))
	}
}

// M3: a sweep removing a digest while an upload indexes the same digest must never leave a row
// without bytes. The index here is a mutex-guarded set; an upload stages, writes its row, then
// commits, exactly as the handler does, while a sweeper repeatedly "deletes the row and then the
// bytes". Whatever the interleaving, a row that exists at the end has its file.
func TestSweepNeverStrandsARowWithoutBytes(t *testing.T) {
	blobs := newBlobs(t)
	content := "shared bytes"
	sha := hexSum(content)

	var mu sync.Mutex
	rows := 0 // rows naming sha
	referenced := func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return rows > 0, nil
	}

	for round := 0; round < 300; round++ {
		mu.Lock()
		rows = 1 // the old recording, about to be swept
		mu.Unlock()
		if _, err := blobs.Put(context.Background(), strings.NewReader(content), sha, int64(len(content)), 100); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { // the sweep: delete the row, then the bytes
			defer wg.Done()
			mu.Lock()
			rows--
			mu.Unlock()
			_, _ = blobs.RemoveUnlessReferenced(sha, referenced)
		}()
		go func() { // an upload of the same bytes: stage, index, commit
			defer wg.Done()
			st, _, err := blobs.Stage(context.Background(), strings.NewReader(content), sha, int64(len(content)), 100)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			rows++
			mu.Unlock()
			if err := st.Commit(); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()

		mu.Lock()
		have := rows
		mu.Unlock()
		if have > 0 {
			f, _, err := blobs.Open(sha)
			if err != nil {
				t.Fatalf("round %d: a row names %s but its bytes are gone", round, sha[:8])
			}
			f.Close()
		}
		// Reset for the next round.
		_, _ = blobs.Remove(sha)
	}
}

func TestRemoveUnlessReferencedRestoresWhatIsStillNamed(t *testing.T) {
	blobs := newBlobs(t)
	sha := putBlob(t, blobs, "named")
	removed, err := blobs.RemoveUnlessReferenced(sha, func() (bool, error) { return true, nil })
	if err != nil || removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	f, _, err := blobs.Open(sha)
	if err != nil {
		t.Fatalf("a referenced blob was not restored: %v", err)
	}
	f.Close()
	entries, _ := os.ReadDir(blobs.tmp)
	if len(entries) != 0 {
		t.Errorf("trash left behind: %d files", len(entries))
	}

	// An index error also restores it: failing closed means keeping the bytes.
	if removed, err := blobs.RemoveUnlessReferenced(sha, func() (bool, error) { return false, errors.New("db down") }); removed || err == nil {
		t.Errorf("removed=%v err=%v on an index error", removed, err)
	}
	if f, _, err := blobs.Open(sha); err != nil {
		t.Errorf("blob lost on an index error: %v", err)
	} else {
		f.Close()
	}
}

// The same race, with the interleaving forced: the index says "not referenced" and, before the
// sweeper acts on that answer, an upload of the same bytes indexes and commits. Checking first and
// removing second would delete the upload's bytes; moving the file aside first does not.
func TestSweepDoesNotDeleteBytesAnUploadIndexedAfterTheCheck(t *testing.T) {
	blobs := newBlobs(t)
	content := "shared bytes"
	sha := putBlob(t, blobs, content)

	rows := 0 // the old row was deleted; nothing names the digest yet
	uploaded := false
	referenced := func() (bool, error) {
		answer := rows > 0 // computed before the upload lands
		if !uploaded {
			uploaded = true
			st, _, err := blobs.Stage(context.Background(), strings.NewReader(content), sha, int64(len(content)), 100)
			if err != nil {
				t.Fatal(err)
			}
			rows++ // the new row
			if err := st.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return answer, nil
	}

	if _, err := blobs.RemoveUnlessReferenced(sha, referenced); err != nil {
		t.Fatal(err)
	}
	f, _, err := blobs.Open(sha)
	if err != nil {
		t.Fatal("the sweep deleted the bytes of a recording indexed after its check: a row with no bytes")
	}
	f.Close()
}
