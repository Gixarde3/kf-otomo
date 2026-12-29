package store_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

// TestCopiesBootingTogetherRebuildTheIndex: several copies rebuild the same index at once,
// as they do when they boot together. Each builds into a scratch key of its own, so none
// fails its rename (a shared scratch key let one copy clear or rename another's), and the
// lanes end up as Postgres has them, with no expiry left on a live lane
// (design/38-replica-audit.md).
func TestCopiesBootingTogetherRebuildTheIndex(t *testing.T) {
	q, prefix, ctx := newQueue(t)
	pool := "pool-" + newID()
	standard := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}
	practice := store.Lane{PoolID: pool, SettingsKey: "mode=practice"}
	for i := range 8 {
		req := party(pool, 1+i%3)
		if i%2 == 0 {
			req.Settings = map[string]string{"mode": "practice"}
		}
		if _, _, err := q.Enqueue(ctx, req); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	want := lanes(t, q.Index, standard, practice)

	vk, _ := testdb.Valkey(t)
	for round := range 5 {
		testdb.DeleteKeys(t, vk, prefix)
		const copies = 4
		var wg sync.WaitGroup
		errs := make([]error, copies)
		for i := range copies {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := &store.Queue{DB: q.DB, Index: store.NewIndex(vk, prefix)}
				_, errs[i] = c.RebuildIndex(ctx)
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d, copy %d: rebuild: %v", round, i, err)
			}
		}
		if got := lanes(t, q.Index, standard, practice); !lanesEqual(got, want) {
			t.Fatalf("round %d: index = %v, want %v", round, got, want)
		}
		for _, l := range []store.Lane{standard, practice} {
			ttl, err := vk.Do(ctx, vk.B().Pttl().Key(q.Index.QueueKey(l)).Build()).AsInt64()
			if err != nil {
				t.Fatal(err)
			}
			if ttl != -1 {
				t.Fatalf("round %d: live lane %v has an expiry (pttl %d)", round, l, ttl)
			}
		}
		keys, err := vk.Do(ctx, vk.B().Keys().Pattern(prefix+"*").Build()).AsStrSlice()
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if strings.Contains(k, ":rebuild") {
				t.Fatalf("round %d: scratch key %s left behind", round, k)
			}
		}
	}
}
