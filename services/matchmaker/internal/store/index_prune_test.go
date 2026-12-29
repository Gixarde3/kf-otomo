package store_test

import (
	"slices"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// TestPruneDropsEntriesThatLeftTheQueue: a cancelled entry's member stays in its lane until the
// prune drops it, while queued entries keep theirs. Nothing else removes a member, so without
// the prune a lane grew until the next start rebuilt it.
func TestPruneDropsEntriesThatLeftTheQueue(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool := "pool-" + newID()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}
	var entries []store.Entry
	var parties []string
	for i := range 3 {
		req := party(pool, 1)
		e, _, err := q.Enqueue(ctx, req)
		if err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
		entries = append(entries, e)
		parties = append(parties, req.PartyID)
		time.Sleep(2 * time.Millisecond)
	}
	if _, err := q.DB.Cancel(ctx, parties[1]); err != nil {
		t.Fatal(err)
	}
	if got := lanes(t, q.Index, lane)[lane]; len(got) != 3 {
		t.Fatalf("before the prune the lane holds %v, want all three members", got)
	}

	// A margin that reaches past the enqueues leaves every member alone.
	if n, err := q.PruneIndex(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("prune with a wide margin removed %d (err %v), want 0", n, err)
	}

	n, err := q.PruneIndex(ctx, -time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("prune removed %d, want 1", n)
	}
	want := []string{entries[0].EntryID, entries[2].EntryID}
	if got := lanes(t, q.Index, lane)[lane]; !slices.Equal(got, want) {
		t.Fatalf("after the prune the lane holds %v, want %v", got, want)
	}

	// Once the last entries leave, the lane key goes too.
	for _, p := range []string{parties[0], parties[2]} {
		if _, err := q.DB.Cancel(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.PruneIndex(ctx, -time.Second); err != nil {
		t.Fatal(err)
	}
	if got := lanes(t, q.Index, lane)[lane]; len(got) != 0 {
		t.Fatalf("lane still holds %v after every entry left", got)
	}
}
