package recording_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/store"
	"github.com/otomo-live/otomo/services/patch/internal/testdb"
)

// Several copies of Patch sharing one database and one recording volume
// (design/38-replica-audit.md, the patch section).

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func blobPath(root, sha string) string {
	return filepath.Join(root, "blobs", sha[0:2], sha[2:4], sha)
}

func exists(t *testing.T, root, sha string) bool {
	t.Helper()
	_, err := os.Stat(blobPath(root, sha))
	return err == nil
}

func TestTheVolumeWalkRunsOnOneCopyAtATimeAndSparesFreshFiles(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	repo := recording.NewRepo(pool)
	root := t.TempDir()
	// Two copies, each with its own handle on the one shared volume.
	volA, err := recording.NewBlobs(root)
	if err != nil {
		t.Fatal(err)
	}
	volB, err := recording.NewBlobs(root)
	if err != nil {
		t.Fatal(err)
	}
	put := func(content string, age time.Duration) string {
		t.Helper()
		sha := digest([]byte(content))
		if _, err := volA.Put(ctx, bytes.NewReader([]byte(content)), sha, int64(len(content)), 1<<20); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(blobPath(root, sha), at, at); err != nil {
			t.Fatal(err)
		}
		return sha
	}
	indexed := put("indexed replay", 3*time.Hour)
	if _, _, err := repo.Put(ctx, fixture("indexed", []byte("indexed replay"), "p1")); err != nil {
		t.Fatal(err)
	}
	orphan := put("orphan replay", 3*time.Hour)
	// A game server's upload puts its bytes in place a moment before its row commits, maybe on
	// another copy: it is unindexed, and inside the grace period.
	inFlight := put("upload in flight", 0)

	entered, release := make(chan struct{}), make(chan struct{})
	exclusive := func(hold bool) func(context.Context, func(context.Context)) (bool, error) {
		return func(ctx context.Context, fn func(context.Context)) (bool, error) {
			return store.TryExclusive(ctx, pool, store.OrphanLockKey, func(ctx context.Context) {
				if hold {
					close(entered)
					<-release
				}
				fn(ctx)
			})
		}
	}
	a := &recording.Sweeper{Store: repo, Blobs: volA, OrphanGrace: time.Hour, Exclusive: exclusive(true), Log: quiet}
	b := &recording.Sweeper{Store: repo, Blobs: volB, OrphanGrace: time.Hour, Exclusive: exclusive(false), Log: quiet}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := a.Pass(ctx); err != nil {
			t.Error(err)
		}
	}()
	<-entered
	// A holds the lock: B's pass must not walk (it would have removed the orphan).
	if _, err := b.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(t, root, orphan) {
		t.Fatal("a second copy walked the volume while the first held the lock")
	}
	close(release)
	<-done

	if exists(t, root, orphan) {
		t.Error("the walk left an old orphan")
	}
	if !exists(t, root, indexed) {
		t.Error("the walk removed an indexed blob")
	}
	if !exists(t, root, inFlight) {
		t.Error("the walk removed an unindexed blob inside the grace period")
	}

	// The walk is recorded, so another copy whose turn comes within the hour takes the figure
	// instead of walking again.
	late := put("late orphan", 3*time.Hour)
	c := &recording.Sweeper{Store: repo, Blobs: volB, OrphanGrace: time.Hour, Exclusive: exclusive(false), Log: quiet}
	if _, err := c.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(t, root, late) {
		t.Error("a copy walked again although another walked within the period")
	}
	// The figure is the volume as the walk found it, the orphan it then removed included.
	want := int64(len("indexed replay") + len("orphan replay") + len("upload in flight"))
	if volA.DiskBytes() != want || volB.DiskBytes() != want {
		t.Errorf("DiskBytes: walker %d, other copy %d, want %d", volA.DiskBytes(), volB.DiskBytes(), want)
	}
}

func TestVolumeCheckSaysWhenACopyIsOnAnotherVolume(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	repo := recording.NewRepo(pool)
	shared, other := t.TempDir(), t.TempDir()
	check := func(root string) *recording.VolumeCheck {
		t.Helper()
		vol, err := recording.NewBlobs(root)
		if err != nil {
			t.Fatal(err)
		}
		return &recording.VolumeCheck{Store: repo, Blobs: vol, ID: recording.NewCopyID(), Log: quiet}
	}
	missing := func(v *recording.VolumeCheck) []string {
		t.Helper()
		got, err := v.Check(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(got)
		return got
	}

	a, b := check(shared), check(shared)
	if got := missing(a); len(got) != 0 {
		t.Errorf("alone: %v", got)
	}
	if got := missing(b); len(got) != 0 {
		t.Errorf("b on the shared volume: %v", got)
	}
	if got := missing(a); len(got) != 0 {
		t.Errorf("a on the shared volume: %v", got)
	}

	c := check(other)
	want := []string{a.ID, b.ID}
	sort.Strings(want)
	if got := missing(c); !reflect.DeepEqual(got, want) {
		t.Errorf("c on its own volume sees %v missing, want %v", got, want)
	}
	if got := missing(a); !reflect.DeepEqual(got, []string{c.ID}) {
		t.Errorf("a sees %v missing, want c", got)
	}

	// A copy that stops forgets itself, and the alarm clears.
	if err := repo.ForgetCopy(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if got := missing(a); len(got) != 0 {
		t.Errorf("after c stopped: %v", got)
	}
}

func TestTheReportLimitHoldsUnderConcurrentRequests(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	repo := recording.NewRepo(pool)
	const n, limit = 8, 3
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("reported-%d", i)
		if _, _, err := repo.Put(ctx, fixture(id, []byte(id), "p1")); err != nil {
			t.Fatal(err)
		}
	}
	var (
		wg              sync.WaitGroup
		mu              sync.Mutex
		created, capped int
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ok, err := repo.AddReportWithin(ctx, fmt.Sprintf("reported-%d", i), "reporter", "spam", "", limit, time.Now().Add(-24*time.Hour))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, recording.ErrReportLimit):
				capped++
			case err != nil:
				t.Error(err)
			case ok:
				created++
			}
		}(i)
	}
	wg.Wait()
	if created != limit || capped != n-limit {
		t.Errorf("created %d, refused %d; want %d and %d", created, capped, limit, n-limit)
	}
}
