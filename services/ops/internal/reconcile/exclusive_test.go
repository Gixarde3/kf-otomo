package reconcile

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/ops/internal/store"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// countingPatch counts the fetches one copy makes.
type countingPatch struct {
	*fakePatch
	n atomic.Int64
}

func (c *countingPatch) Fetch(ctx context.Context, channel, etag string, wait time.Duration) (Policy, string, error) {
	c.n.Add(1)
	return c.fakePatch.Fetch(ctx, channel, etag, wait)
}

// copyOf is one copy of ops' reconciler: its own pool on the shared database, its own
// view of Patch, the shared cache.
func copyOf(t *testing.T, patch Fetcher, cache Store) *Reconciler {
	t.Helper()
	db, _ := testdb.Open(t)
	r, _ := newReconciler(t, patch, cache)
	r.interval = 30 * time.Millisecond
	r.Exclusive = func(ctx context.Context, fn func(context.Context)) (bool, error) {
		return db.TryExclusive(ctx, store.ReconcileLockKey, fn)
	}
	return r
}

func start(t *testing.T, r *Reconciler) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not stop")
		}
	}
}

// TestOnlyOneCopyReconciles is design/38-replica-audit.md's ops finding: two copies of ops
// run the reconciler at once, and only the one holding the lock fetches or writes, so a
// copy that asks a Patch copy still on an older release cannot write it back over the
// newer one and flap the update gate. When the holder is killed the other takes over
// within an interval, starting from the cache rather than from what it held before.
func TestOnlyOneCopyReconciles(t *testing.T) {
	cache := newFakeStore()
	fresh, lagging := &countingPatch{fakePatch: newFakePatch()}, &countingPatch{fakePatch: newFakePatch()}
	fresh.set(live(5), false)
	lagging.set(live(4), false) // a Patch copy that has not loaded release 5 yet

	a, b := copyOf(t, fresh, cache), copyOf(t, lagging, cache)
	stopA := start(t, a)
	waitFor(t, func() bool { row, _, _ := cache.row("live"); return row.ReleaseID == 5 })

	stopB := start(t, b)
	defer stopB()
	// Many of B's intervals pass: it never gets the lock, never asks Patch, never writes.
	time.Sleep(20 * b.interval)
	if row, _, _ := cache.row("live"); row.ReleaseID != 5 {
		t.Fatalf("the cache moved to %d while A held the lock", row.ReleaseID)
	}
	if n := lagging.n.Load(); n != 0 {
		t.Fatalf("B fetched %d times without the lock", n)
	}
	if testutil.ToFloat64(a.releaseID.WithLabelValues("live")) != 5 {
		t.Fatal("A does not report the release it follows")
	}

	// A is killed; B takes over, polls its Patch and follows it.
	stopA()
	if n := testutil.CollectAndCount(a.releaseID); n != 0 {
		t.Fatalf("A still reports %d release gauges after its term", n)
	}
	waitFor(t, func() bool { row, _, _ := cache.row("live"); return row.ReleaseID == 4 })
	if lagging.n.Load() == 0 {
		t.Fatal("B wrote without fetching")
	}
}
