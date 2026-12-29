package cdn

import (
	"context"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/patch/internal/manifest"
	"github.com/otomo-live/otomo/services/patch/internal/store"
)

// gatedStore is a memStore whose Put waits until release is closed, so a test can hold one
// copy in the middle of its uploads.
type gatedStore struct {
	*memStore
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (g *gatedStore) Put(ctx context.Context, key string, f *os.File, size int64, sha string, o PutOptions) error {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	return g.memStore.Put(ctx, key, f, size, sha, o)
}

func (g *gatedStore) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.puts
}

// Two copies of Patch mirroring the same release: one uploads, the other only looks, and then
// redirects to what the first uploaded (design/38-replica-audit.md, the patch section). The lock
// is on Config's database, which is the one PATCH_TEST_DATABASE_URL names.
func TestOnlyOneCopyUploadsAndTheOtherFindsTheResult(t *testing.T) {
	url := os.Getenv("PATCH_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PATCH_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exclusive := func(ctx context.Context, fn func(context.Context)) (bool, error) {
		return store.TryExclusive(ctx, pool, store.CDNLockKey, fn)
	}

	root, dir := newRoot(t)
	a, b := writeBlob(t, dir, "live-doc-a"), writeBlob(t, dir, "live-doc-b")
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": entryFor("live", a, b)}))
	bucket := &gatedStore{memStore: newMemStore(), entered: make(chan struct{}), release: make(chan struct{})}

	first, second := newSyncer(bucket, root, holder), newSyncer(bucket, root, holder)
	first.Exclusive, second.Exclusive = exclusive, exclusive

	type result struct{ failed, pending int }
	done := make(chan result, 1)
	go func() {
		f, p := first.pass(ctx)
		done <- result{f, p}
	}()
	<-bucket.entered

	// The first copy holds the lock and is uploading: the second uploads nothing and waits.
	failed, pending := second.pass(ctx)
	if failed != 0 || pending != 2 {
		t.Errorf("second copy while the first uploads: failed %d, pending %d; want 0, 2", failed, pending)
	}
	if bucket.count() != 0 {
		t.Errorf("the second copy uploaded %d blobs", bucket.count())
	}

	close(bucket.release)
	if r := <-done; r.failed != 0 || r.pending != 0 {
		t.Fatalf("first copy: %+v", r)
	}
	if bucket.count() != 2 {
		t.Errorf("puts = %d, want 2 (each blob once)", bucket.count())
	}

	// The second copy's next look finds both, uploads nothing, and may redirect to them.
	if failed, pending := second.pass(ctx); failed != 0 || pending != 0 {
		t.Errorf("second copy afterwards: failed %d, pending %d", failed, pending)
	}
	if bucket.count() != 2 || second.Status().Present != 2 {
		t.Errorf("puts %d, present on the second copy %d", bucket.count(), second.Status().Present)
	}
}
