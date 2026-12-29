package store_test

import (
	"context"
	"testing"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

// Two copies reaching for the repair lock at once: the second is turned away without
// waiting while the first holds it, and takes it once the first is done. Skips without
// MATCHMAKER_TEST_DATABASE_URL.
func TestTryExclusiveAdmitsOneCopyAtATime(t *testing.T) {
	db, ctx := testdb.Open(t)
	const key = store.RepairLockKey

	ranFirst, err := db.TryExclusive(ctx, key, func(ctx context.Context) {
		ranSecond, err := db.TryExclusive(ctx, key, func(context.Context) {
			t.Error("a second copy ran while the first held the lock")
		})
		if err != nil || ranSecond {
			t.Errorf("second copy: ran=%v err=%v, want turned away", ranSecond, err)
		}
	})
	if err != nil || !ranFirst {
		t.Fatalf("first copy: ran=%v err=%v", ranFirst, err)
	}
	ranAfter, err := db.TryExclusive(ctx, key, func(context.Context) {})
	if err != nil || !ranAfter {
		t.Errorf("after the first finished: ran=%v err=%v, want the lock free", ranAfter, err)
	}
}

// A pass that is cancelled part way still gives the lock back.
func TestTryExclusiveReleasesOnCancel(t *testing.T) {
	db, ctx := testdb.Open(t)
	cctx, cancel := context.WithCancel(ctx)
	_, _ = db.TryExclusive(cctx, store.RepairLockKey, func(context.Context) { cancel() })
	ran, err := db.TryExclusive(ctx, store.RepairLockKey, func(context.Context) {})
	if err != nil || !ran {
		t.Errorf("after a cancelled pass: ran=%v err=%v, want the lock free", ran, err)
	}
}
