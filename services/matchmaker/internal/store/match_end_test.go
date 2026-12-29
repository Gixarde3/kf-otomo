package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// formActive queues one party per size, claims them all and writes the match active on a fresh
// allocation, the way formation does after the Allocator reserved a server. It returns the match,
// its allocation and the entries.
func formActive(t *testing.T, q *store.Queue, ctx context.Context, sizes ...int) (string, string, []store.Entry) {
	t.Helper()
	pool, _ := enqueueParties(t, q, ctx, sizes...)
	lane := laneOf(pool)
	total := 0
	for _, s := range sizes {
		total += s
	}
	matchID, allocationID := newID(), newID()
	claim, err := q.DB.ClaimForMatch(ctx, lane, sizeOf(total), matchID, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	groups := make([]store.MatchGroup, 0, len(claim.Entries))
	for _, e := range claim.Entries {
		groups = append(groups, groupsOf([]store.Entry{e}, e.PartySize)...)
	}
	if err := q.DB.FormMatch(ctx, store.Formation{
		MatchID: matchID,
		Lane:    claim.Lane,
		Groups:  groups,
		Placement: store.Placement{
			AllocationID: allocationID,
			Transport:    "otomo-udp",
			Region:       "default",
			Descriptor:   []byte(`{"transport":"otomo-udp","region":"default"}`),
		},
	}); err != nil {
		t.Fatalf("form match: %v", err)
	}
	return matchID, allocationID, claim.Entries
}

type endedEntry struct {
	status string
	reason *string
	ended  bool
}

func readEnded(t *testing.T, db *store.DB, entryID string) endedEntry {
	t.Helper()
	var e endedEntry
	if err := db.Pool.QueryRow(context.Background(), `
		SELECT status, end_reason, ended_at IS NOT NULL FROM queue_entry WHERE entry_id = $1::uuid`,
		entryID).Scan(&e.status, &e.reason, &e.ended); err != nil {
		t.Fatalf("read entry %s: %v", entryID, err)
	}
	return e
}

func matchStatus(t *testing.T, db *store.DB, matchID string) (string, bool) {
	t.Helper()
	var (
		status string
		ended  bool
	)
	if err := db.Pool.QueryRow(context.Background(), `
		SELECT status, ended_at IS NOT NULL FROM match WHERE match_id = $1::uuid`, matchID).
		Scan(&status, &ended); err != nil {
		t.Fatalf("read match %s: %v", matchID, err)
	}
	return status, ended
}

// The Allocator's end closes the match and every entry in it, with the Allocator's reason, and
// names the parties it freed so each can be told. A freed party can queue again.
func TestEndPlacedEndsTheMatchAndFreesItsParties(t *testing.T) {
	q, _, ctx := newQueue(t)
	matchID, allocationID, entries := formActive(t, q, ctx, 1, 2)

	parties, err := q.DB.EndPlaced(ctx, matchID, allocationID, "server_dead")
	if err != nil {
		t.Fatalf("EndPlaced: %v", err)
	}
	want := []string{entries[0].PartyID, entries[1].PartyID}
	slices.Sort(want)
	slices.Sort(parties)
	if !slices.Equal(parties, want) {
		t.Fatalf("parties = %v, want %v", parties, want)
	}

	if status, ended := matchStatus(t, q.DB, matchID); status != store.MatchEnded || !ended {
		t.Fatalf("match = %s ended_at set %v, want ended with a time", status, ended)
	}
	for _, e := range entries {
		got := readEnded(t, q.DB, e.EntryID)
		if got.status != store.StatusEnded || got.reason == nil || *got.reason != "server_dead" || !got.ended {
			t.Fatalf("entry %s = %+v, want ended for server_dead", e.EntryID, got)
		}
	}

	if _, _, err := q.Enqueue(ctx, store.EnqueueRequest{
		PartyID: entries[0].PartyID, PoolID: "pool-" + newID(),
		Settings: map[string]string{"mode": "standard"}, PartySize: 1,
	}); err != nil {
		t.Fatalf("a freed party could not queue again: %v", err)
	}
}

// A repeated delivery finds nothing left to end: it names no party, so nobody is told twice.
func TestEndPlacedTwiceEndsOnce(t *testing.T) {
	q, _, ctx := newQueue(t)
	matchID, allocationID, _ := formActive(t, q, ctx, 1, 1)

	if _, err := q.DB.EndPlaced(ctx, matchID, allocationID, "ended"); err != nil {
		t.Fatal(err)
	}
	parties, err := q.DB.EndPlaced(ctx, matchID, allocationID, "expired")
	if err != nil {
		t.Fatalf("second EndPlaced: %v", err)
	}
	if len(parties) != 0 {
		t.Fatalf("the second delivery freed %v again", parties)
	}
	var reasons []string
	rows, err := q.DB.Pool.Query(ctx, `SELECT end_reason FROM queue_entry WHERE match_id = $1::uuid`, matchID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatal(err)
		}
		reasons = append(reasons, r)
	}
	if len(reasons) != 2 || reasons[0] != "ended" || reasons[1] != "ended" {
		t.Fatalf("end reasons = %v, want the first delivery's on both entries", reasons)
	}
}

// An end that names another allocation is not this match's: the server the match runs on has not
// ended, so nothing changes. That is what stops an end for a stale or forged allocation closing a
// live match.
func TestEndPlacedIgnoresAnotherAllocation(t *testing.T) {
	q, _, ctx := newQueue(t)
	matchID, _, entries := formActive(t, q, ctx, 1, 1)

	parties, err := q.DB.EndPlaced(ctx, matchID, newID(), "ended")
	if err != nil {
		t.Fatalf("EndPlaced: %v", err)
	}
	if len(parties) != 0 {
		t.Fatalf("an end for another allocation freed %v", parties)
	}
	if status, _ := matchStatus(t, q.DB, matchID); status != store.MatchActive {
		t.Fatalf("match = %s, want still active", status)
	}
	for _, e := range entries {
		if got := readEnded(t, q.DB, e.EntryID); got.status != store.StatusMatched {
			t.Fatalf("entry %s = %+v, want still matched", e.EntryID, got)
		}
	}
}

// An unknown match is not an error: the Allocator's outbox retries anything that is, and there is
// nothing a retry could change.
func TestEndPlacedIgnoresAnUnknownMatch(t *testing.T) {
	q, _, ctx := newQueue(t)
	parties, err := q.DB.EndPlaced(ctx, newID(), newID(), "ended")
	if err != nil || len(parties) != 0 {
		t.Fatalf("EndPlaced = %v, %v; want nothing and no error", parties, err)
	}
}

// The Allocator's end never makes a claim due. A server dying or a reservation expiring is not a
// match the players finished, and decision T1 keeps the caller that registers a roster from also
// declaring the match it is paid for over: only a game server's end does that.
func TestEndPlacedLeavesTheClaimAlone(t *testing.T) {
	q, _, ctx := newQueue(t)
	matchID, allocationID, _ := formActive(t, q, ctx, 1)
	matches := store.NewMatches(q.DB, nil)
	if _, err := matches.Register(ctx, matchID, "allocator", []string{newID()}); err != nil {
		t.Fatalf("register: %v", err)
	}

	if _, err := q.DB.EndPlaced(ctx, matchID, allocationID, "ended"); err != nil {
		t.Fatal(err)
	}
	if n := countOf(t, q.DB, `SELECT count(*) FROM match_record WHERE match_id = $1::uuid AND ended_at IS NOT NULL`, matchID); n != 0 {
		t.Fatal("the Allocator's end made the match's claim due")
	}
}
