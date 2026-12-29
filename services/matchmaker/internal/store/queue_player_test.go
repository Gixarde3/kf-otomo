package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// descriptor is the Allocator's answer as a room server carries it (design/22 §2.2): a host, a
// port triple and proxied, plus the transport and region. Formation stores it byte for byte, and
// the player read hands it back unchanged — that is the property these tests hold.
const descriptor = `{"transport":"otomo-udp","region":"default","host":"10.0.0.5",` +
	`"ports":{"master":7777,"game":7778,"name":7779},"proxied":true}`

// formMatch forms a match of one party from what is queued in pool, the way the worker does:
// claim, then write the match with the Allocator's descriptor in one transaction. It returns the
// party's entry.
func formMatch(t *testing.T, q *store.Queue, ctx context.Context, pool string, entries []store.Entry) string {
	t.Helper()
	matchID := newID()
	// A pool exactly the size of these parties, so the claim takes all of them.
	players := 0
	for _, e := range entries {
		players += e.PartySize
	}
	claim, err := q.DB.ClaimForMatch(ctx, laneOf(pool), store.Policy{MatchSize: players, PartyMaxSize: players}, matchID, 30*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := q.DB.FormMatch(ctx, store.Formation{
		MatchID: matchID,
		Lane:    claim.Lane,
		Groups:  groupsOf(claim.Entries, 2),
		Placement: store.Placement{
			AllocationID: newID(),
			Transport:    "otomo-udp",
			Region:       "default",
			Descriptor:   json.RawMessage(descriptor),
		},
	}); err != nil {
		t.Fatalf("form match: %v", err)
	}
	return matchID
}

// TestCancelIsIdempotent: cancelling withdraws the entry, a second cancel answers the same entry
// rather than an error, and the party can queue again with a new ticket — the entry is finished,
// not the party.
func TestCancelIsIdempotent(t *testing.T) {
	q, _, ctx := newQueue(t)
	first, _, err := q.Enqueue(ctx, party("pool-"+newID(), 2))
	if err != nil {
		t.Fatal(err)
	}

	got, err := q.DB.Cancel(ctx, first.PartyID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !got.Cancelled || got.Entry.TicketID != first.TicketID || got.Entry.Status != store.StatusCancelled {
		t.Fatalf("cancel = %+v, want the entry cancelled", got)
	}

	again, err := q.DB.Cancel(ctx, first.PartyID)
	if err != nil {
		t.Fatalf("second cancel: %v", err)
	}
	if again.Cancelled {
		t.Error("the second cancel claims it did something")
	}
	if again.Entry.TicketID != first.TicketID {
		t.Errorf("second cancel answered ticket %q, want %q", again.Entry.TicketID, first.TicketID)
	}

	next, _, err := q.Enqueue(ctx, store.EnqueueRequest{
		PartyID: first.PartyID, PoolID: first.PoolID, PartySize: 2,
		Settings: map[string]string{"mode": "standard"},
	})
	if err != nil {
		t.Fatalf("re-enqueue after a cancel: %v", err)
	}
	if next.TicketID == first.TicketID {
		t.Error("a re-queued party reused the cancelled entry's ticket")
	}
}

// TestCancelWithoutAnEntryIsNotFound: a party that has never queued has nothing to withdraw.
func TestCancelWithoutAnEntryIsNotFound(t *testing.T) {
	q, _, ctx := newQueue(t)
	if _, err := q.DB.Cancel(ctx, newID()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cancel of a party that never queued: %v, want ErrNotFound", err)
	}
}

// TestCancelAfterMatchIsRefusedWithMatched: a party that just matched is told so — the store's
// own ErrAlreadyMatched, which the API answers as 409 already_matched — and its entry stays
// matched rather than becoming cancelled.
func TestCancelAfterMatchIsRefusedWithMatched(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 2)
	formMatch(t, q, ctx, pool, entries)

	if _, err := q.DB.Cancel(ctx, entries[0].PartyID); !errors.Is(err, store.ErrAlreadyMatched) {
		t.Fatalf("cancel after a match: %v, want ErrAlreadyMatched", err)
	}
	if row := readEntry(t, q.DB, entries[0].EntryID); row.status != store.StatusMatched {
		t.Fatalf("the entry is %s after a refused cancel, want matched", row.status)
	}
}

// TestCancelWhileClaimedIsRefused: a claimed entry is a match being placed. Cancelling it would
// take a party out of a match other parties are already in, so it is refused and the caller is
// told the party is being matched.
func TestCancelWhileClaimedIsRefused(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 2)
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), store.Policy{MatchSize: 2, PartyMaxSize: 2}, newID(), 30*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := q.DB.Cancel(ctx, entries[0].PartyID); !errors.Is(err, store.ErrMatchInProgress) {
		t.Fatalf("cancel of a claimed party: %v, want ErrMatchInProgress", err)
	}
}

// TestPartyStateIsIdleWithoutAnEntry: no live entry is idle, not an error. Every player is idle
// most of the time and a poll must be able to say so.
func TestPartyStateIsIdleWithoutAnEntry(t *testing.T) {
	q, _, ctx := newQueue(t)
	state, err := q.DB.PartyState(ctx, newID())
	if err != nil {
		t.Fatalf("PartyState: %v", err)
	}
	if !state.Idle() || state.Match != nil || state.Position != 0 {
		t.Fatalf("state = %+v, want idle", state)
	}
}

// TestPartyStateReportsPositionAndWait: the position is the FIFO place in the lane — 1 for the
// party that has waited longest — and the wait is read from the entry rather than invented.
func TestPartyStateReportsPositionAndWait(t *testing.T) {
	q, _, ctx := newQueue(t)
	_, entries := enqueueParties(t, q, ctx, 2, 2)

	first, err := q.DB.PartyState(ctx, entries[0].PartyID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := q.DB.PartyState(ctx, entries[1].PartyID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Position != 1 || second.Position != 2 {
		t.Fatalf("positions = %d %d, want 1 2", first.Position, second.Position)
	}
	if first.Entry.TicketID != entries[0].TicketID || second.Entry.TicketID != entries[1].TicketID {
		t.Fatalf("state answered other tickets: %q %q", first.Entry.TicketID, second.Entry.TicketID)
	}
	if first.Waited <= 0 || first.Waited > time.Minute {
		t.Fatalf("waited = %v, want a plausible wait", first.Waited)
	}

	// A cancel takes the party out of the lane's order, so the one behind it moves up.
	if _, err := q.DB.Cancel(ctx, entries[0].PartyID); err != nil {
		t.Fatal(err)
	}
	second, err = q.DB.PartyState(ctx, entries[1].PartyID)
	if err != nil {
		t.Fatal(err)
	}
	if second.Position != 1 {
		t.Fatalf("position after the party ahead cancelled = %d, want 1", second.Position)
	}
}

// TestPartyStateReadsTheFormationDescriptor: the matched read answers the match formation wrote
// and the descriptor the Allocator gave it, byte for byte — the object a client connects with.
func TestPartyStateReadsTheFormationDescriptor(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 2)
	matchID := formMatch(t, q, ctx, pool, entries)

	state, err := q.DB.PartyState(ctx, entries[0].PartyID)
	if err != nil {
		t.Fatalf("PartyState: %v", err)
	}
	if state.Match == nil {
		t.Fatalf("state = %+v, want a match", state)
	}
	if state.Match.MatchID != matchID {
		t.Errorf("match id = %q, want %q", state.Match.MatchID, matchID)
	}
	if state.Match.Status != store.MatchActive || state.Match.Transport != "otomo-udp" || state.Match.Region != "default" {
		t.Errorf("match = %+v, want an active otomo-udp match in default", state.Match)
	}
	// jsonb is an object, not bytes: it canonicalises key order and spacing. Comparing the parsed
	// objects is what says no field was added, dropped or changed on the way through the column.
	var want, have map[string]any
	if err := json.Unmarshal([]byte(descriptor), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(state.Match.Descriptor, &have); err != nil {
		t.Fatalf("the stored descriptor is not JSON: %v", err)
	}
	if !reflect.DeepEqual(have, want) {
		t.Errorf("descriptor = %s, want the object %s", state.Match.Descriptor, descriptor)
	}
}
