package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// sized returns entries of the given sizes in FIFO order, for Select.
func sized(sizes ...int) []store.Entry {
	out := make([]store.Entry, len(sizes))
	for i, s := range sizes {
		out[i] = store.Entry{EntryID: string(rune('a' + i)), PartySize: s}
	}
	return out
}

func ids(entries []store.Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.EntryID
	}
	return out
}

// TestSelectIsFirstFitToExactlyMatchSize is R14 and its examples: whole parties, oldest first,
// a party that would overshoot is skipped, and nothing forms short of match_size.
func TestSelectIsFirstFitToExactlyMatchSize(t *testing.T) {
	cases := []struct {
		name      string
		sizes     []int
		matchSize int
		want      []string
	}{
		{"3, 2, 3 at 8 is one match of three parties", []int{3, 2, 3}, 8, []string{"a", "b", "c"}},
		{"the second 4 would overshoot and nothing reaches 8", []int{3, 4, 4}, 8, nil},
		{"3, 4, 1 at 8 is full", []int{3, 4, 1}, 8, []string{"a", "b", "c"}},
		{"a party that would overshoot is skipped for one behind it", []int{3, 4, 2, 1}, 8, []string{"a", "b", "d"}},
		{"it stops at match_size", []int{2, 2, 2, 2, 2}, 8, []string{"a", "b", "c", "d"}},
		{"short of match_size forms nothing", []int{2, 2}, 8, nil},
		{"a lane with nobody forms nothing", nil, 8, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := store.Select(sized(c.sizes...), c.matchSize)
			if !slices.Equal(ids(got), c.want) {
				t.Fatalf("Select(%v, %d) = %v, want %v", c.sizes, c.matchSize, ids(got), c.want)
			}
		})
	}
}

// enqueueIn queues one party of size in pool, settings mode=standard.
func enqueueIn(t *testing.T, q *store.Queue, ctx context.Context, pool string, size int) store.Entry {
	t.Helper()
	time.Sleep(2 * time.Millisecond) // distinct enqueued_at, as enqueueParties does
	e, _, err := q.Enqueue(ctx, store.EnqueueRequest{
		PartyID: newID(), PoolID: pool, Settings: map[string]string{"mode": "standard"}, PartySize: size,
	})
	if err != nil {
		t.Fatalf("enqueue a party of %d in %s: %v", size, pool, err)
	}
	return e
}

// waited sets an entry's enqueued_at to d before now, as if it had waited that long.
func waited(t *testing.T, db *store.DB, e store.Entry, d time.Duration) {
	t.Helper()
	if _, err := db.Pool.Exec(context.Background(), `
		UPDATE queue_entry SET enqueued_at = now() - make_interval(secs => $2) WHERE entry_id = $1::uuid`,
		e.EntryID, d.Seconds()); err != nil {
		t.Fatal(err)
	}
}

// R14 against Postgres: the claim takes whole parties to exactly match_size, whatever their
// number, and a lane that cannot reach it is left untouched.
func TestAClaimTakesWholePartiesToExactlyMatchSize(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 3, 2, 3)
	claim, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(8), newID(), 30*time.Second)
	if err != nil {
		t.Fatalf("claim 3, 2, 3 at 8: %v", err)
	}
	if !slices.Equal(ids(claim.Entries), ids(entries)) || claim.Players() != 8 {
		t.Fatalf("claimed %v (%d players), want all three parties and 8 players", ids(claim.Entries), claim.Players())
	}

	short, entries := enqueueParties(t, q, ctx, 3, 4, 4)
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(short), sizeOf(8), newID(), 30*time.Second); !errors.Is(err, store.ErrNotEnoughEntries) {
		t.Fatalf("claim 3, 4, 4 at 8: err = %v, want ErrNotEnoughEntries", err)
	}
	for _, e := range entries {
		if row := readEntry(t, q.DB, e.EntryID); row.status != store.StatusQueued {
			t.Fatalf("entry %s after a lane that could not fill = %+v, want queued", e.EntryID, row)
		}
	}
}

// R16, the spec's example: a party of two waits in a pool of eight with expand_to duo. Before
// expand_after it waits; after, it is matched as a pair, in duo's lane, at duo's size.
func TestALongWaitExpandsIntoTheTargetPool(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, duo := "pool-"+newID(), "duo-"+newID()
	anchor := enqueueIn(t, q, ctx, pool, 2)
	policy := store.Policy{MatchSize: 8, PartyMaxSize: 4, ExpandAfter: 30 * time.Second,
		ExpandTo: []store.Target{{PoolID: duo, MatchSize: 2, PartyMaxSize: 2}}}

	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), policy, newID(), 30*time.Second); !errors.Is(err, store.ErrNotEnoughEntries) {
		t.Fatalf("claim before expand_after: err = %v, want ErrNotEnoughEntries", err)
	}

	waited(t, q.DB, anchor, 31*time.Second)
	claim, err := q.DB.ClaimForMatch(ctx, laneOf(pool), policy, newID(), 30*time.Second)
	if err != nil {
		t.Fatalf("claim after expand_after: %v", err)
	}
	if claim.Lane != laneOf(duo) || !slices.Equal(ids(claim.Entries), []string{anchor.EntryID}) {
		t.Fatalf("claim = lane %v entries %v, want duo's lane and the anchor alone", claim.Lane, ids(claim.Entries))
	}
}

// R16's union: the anchor first, then the rest of its lane and the target's lane in one FIFO
// order, with any party larger than the target's party_max_size left out rather than split.
func TestExpansionFillsFromBothLanesInFIFOOrder(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, into := "pool-"+newID(), "into-"+newID()
	anchor := enqueueIn(t, q, ctx, pool, 3)
	tooLarge := enqueueIn(t, q, ctx, pool, 4)
	theirs := enqueueIn(t, q, ctx, into, 1)
	ours := enqueueIn(t, q, ctx, pool, 1)
	waited(t, q.DB, anchor, 40*time.Second)
	waited(t, q.DB, tooLarge, 35*time.Second)
	waited(t, q.DB, theirs, 30*time.Second)
	waited(t, q.DB, ours, 25*time.Second)

	// Ten in its own pool cannot be filled from 3, 4 and 1.
	policy := store.Policy{MatchSize: 10, PartyMaxSize: 4, ExpandAfter: 30 * time.Second,
		ExpandTo: []store.Target{{PoolID: into, MatchSize: 4, PartyMaxSize: 3}}}
	claim, err := q.DB.ClaimForMatch(ctx, laneOf(pool), policy, newID(), 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.Lane != laneOf(into) || !slices.Equal(ids(claim.Entries), []string{anchor.EntryID, theirs.EntryID}) {
		t.Fatalf("claim = lane %v entries %v, want %v with the anchor and the older party of one, %s",
			claim.Lane, ids(claim.Entries), laneOf(into), theirs.EntryID)
	}
	for _, e := range []store.Entry{tooLarge, ours} {
		if row := readEntry(t, q.DB, e.EntryID); row.status != store.StatusQueued {
			t.Fatalf("entry %s = %+v, want it still queued in its own lane", e.EntryID, row)
		}
	}
}

// A party larger than the target's party_max_size is left out of the union even when it would
// fill the match exactly: the target pool does not take parties that large (R11, R16).
func TestExpansionLeavesOutAPartyTheTargetDoesNotTake(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, into := "pool-"+newID(), "into-"+newID()
	anchor := enqueueIn(t, q, ctx, pool, 3)
	tooLarge := enqueueIn(t, q, ctx, pool, 4)
	one := enqueueIn(t, q, ctx, into, 1)
	ours := enqueueIn(t, q, ctx, pool, 1)
	three := enqueueIn(t, q, ctx, into, 3)
	for i, e := range []store.Entry{anchor, tooLarge, one, ours, three} {
		waited(t, q.DB, e, time.Duration(40-5*i)*time.Second)
	}

	// 3+4+1 would be eight, but four is over the target's party_max_size of three.
	policy := store.Policy{MatchSize: 16, PartyMaxSize: 4, ExpandAfter: 30 * time.Second,
		ExpandTo: []store.Target{{PoolID: into, MatchSize: 8, PartyMaxSize: 3}}}
	claim, err := q.DB.ClaimForMatch(ctx, laneOf(pool), policy, newID(), 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	want := []string{anchor.EntryID, one.EntryID, ours.EntryID, three.EntryID}
	if !slices.Equal(ids(claim.Entries), want) {
		t.Fatalf("claimed %v, want %v without the party of four", ids(claim.Entries), want)
	}
	if row := readEntry(t, q.DB, tooLarge.EntryID); row.status != store.StatusQueued {
		t.Fatalf("the party of four = %+v, want it still queued", row)
	}
}

// An anchor larger than a target's party_max_size never expands into it: that would split it.
func TestAnAnchorTooLargeForTheTargetDoesNotExpand(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, duo := "pool-"+newID(), "duo-"+newID()
	anchor := enqueueIn(t, q, ctx, pool, 4)
	enqueueIn(t, q, ctx, duo, 2)
	waited(t, q.DB, anchor, time.Minute)

	policy := store.Policy{MatchSize: 8, PartyMaxSize: 4, ExpandAfter: 30 * time.Second,
		ExpandTo: []store.Target{{PoolID: duo, MatchSize: 2, PartyMaxSize: 2}}}
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), policy, newID(), 30*time.Second); !errors.Is(err, store.ErrNotEnoughEntries) {
		t.Fatalf("claim: err = %v, want ErrNotEnoughEntries (a party of four cannot be split into duo)", err)
	}
	if row := readEntry(t, q.DB, anchor.EntryID); row.status != store.StatusQueued {
		t.Fatalf("anchor = %+v, want it still queued", row)
	}
}

// R15: the anchor, and only the anchor, is failed once it has waited max_wait; one per call.
func TestFailExpiredAnchorFailsOneAnchorOnceItHasWaited(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 2, 2)
	lane := laneOf(pool)

	if _, failed, err := q.DB.FailExpiredAnchor(ctx, lane, 3*time.Minute); err != nil || failed {
		t.Fatalf("before max_wait: failed %v, err %v; want nothing failed", failed, err)
	}

	waited(t, q.DB, entries[0], 4*time.Minute)
	waited(t, q.DB, entries[1], 4*time.Minute-time.Second)
	got, failed, err := q.DB.FailExpiredAnchor(ctx, lane, 3*time.Minute)
	if err != nil || !failed || got.EntryID != entries[0].EntryID {
		t.Fatalf("after max_wait: %s, failed %v, err %v; want the anchor %s", got.EntryID, failed, err, entries[0].EntryID)
	}
	var status, reason string
	if err := q.DB.Pool.QueryRow(ctx, `SELECT status, end_reason FROM queue_entry WHERE entry_id = $1::uuid`,
		entries[0].EntryID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != store.StatusFailed || reason != "timeout" {
		t.Fatalf("the anchor = %s/%s, want failed/timeout", status, reason)
	}
	if row := readEntry(t, q.DB, entries[1].EntryID); row.status != store.StatusQueued {
		t.Fatalf("the second entry = %+v, want it queued: one entry per pass", row)
	}
}

// A claimed anchor is a party being matched, and a timeout must never take it from the match.
func TestFailExpiredAnchorNeverFailsAClaimedEntry(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 1)
	waited(t, q.DB, entries[0], time.Hour)
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(1), newID(), 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, failed, err := q.DB.FailExpiredAnchor(ctx, laneOf(pool), time.Minute); err != nil || failed {
		t.Fatalf("failed %v, err %v; want a claimed entry left alone", failed, err)
	}
	if row := readEntry(t, q.DB, entries[0].EntryID); row.status != store.StatusClaimed {
		t.Fatalf("entry = %+v, want it still claimed", row)
	}
}
