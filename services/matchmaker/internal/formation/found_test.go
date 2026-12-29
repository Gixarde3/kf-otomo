package formation

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// fakeFound records the matches the worker reported as written.
type fakeFound struct {
	mu        sync.Mutex
	matchID   string
	parties   []string
	placement json.RawMessage
	calls     int
	err       error
}

func (f *fakeFound) Matched(_ context.Context, matchID string, parties []string, placement json.RawMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.matchID, f.parties, f.placement = matchID, parties, placement
	return f.err
}

// Once a match is written its parties are moved into it in Session (§4 step 7), with the
// match id and the Allocator's descriptor, after the commit and never before.
func TestAFormedMatchMovesItsPartiesToMatched(t *testing.T) {
	entries := newEntries(2, 2)
	descriptor := json.RawMessage(`{"transport":"otomo-udp","region":"eu-1"}`)
	found := &fakeFound{}
	q := &fakeQueue{results: []claimResult{{entries: entries}}}
	w := &Worker{
		Queue: q,
		Placement: &fakePlacement{result: store.Placement{
			AllocationID: uuid.New().String(), Transport: "otomo-udp", Region: "eu-1", Descriptor: descriptor,
		}},
		Roster: fakeRoster{playersPerParty: 2},
		Rules:  poolsOf(4, testPool),
		Found:  found,
		Logger: quietLogger(),
	}

	at := w.Attempt(context.Background(), newLane())
	if at.Outcome != OutcomeFormed {
		t.Fatalf("outcome = %s (%s)", at.Outcome, at.Reason)
	}
	want := []string{entries[0].PartyID, entries[1].PartyID}
	if found.calls != 1 || found.matchID != at.MatchID || !slices.Equal(found.parties, want) ||
		string(found.placement) != string(descriptor) {
		t.Fatalf("Matched(%q, %v, %s) x%d, want match %s, parties %v and the descriptor once",
			found.matchID, found.parties, found.placement, found.calls, at.MatchID, want)
	}
}

// A match that was not written moves nobody, and a Session that cannot be told does not undo
// a match that was.
func TestOnlyAWrittenMatchMovesItsParties(t *testing.T) {
	found := &fakeFound{}
	w := &Worker{
		Queue:     &fakeQueue{results: []claimResult{{entries: newEntries(2, 2)}}},
		Placement: &fakePlacement{err: errors.New("no server")},
		Roster:    fakeRoster{playersPerParty: 2},
		Rules:     poolsOf(4, testPool),
		Found:     found,
		Logger:    quietLogger(),
	}
	if at := w.Attempt(context.Background(), newLane()); at.Outcome == OutcomeFormed || found.calls != 0 {
		t.Fatalf("outcome %s with %d moves, want no match and nobody moved", at.Outcome, found.calls)
	}

	found.err = errors.New("session down")
	w.Placement = &fakePlacement{result: store.Placement{
		AllocationID: uuid.New().String(), Transport: "otomo-udp", Region: "eu-1", Descriptor: json.RawMessage(`{}`),
	}}
	w.Queue = &fakeQueue{results: []claimResult{{entries: newEntries(2, 2)}}}
	if at := w.Attempt(context.Background(), newLane()); at.Outcome != OutcomeFormed {
		t.Fatalf("a Session that could not be told turned a written match into %s", at.Outcome)
	}
}

type fakeMatchNotifier struct {
	mu      sync.Mutex
	parties []string
	calls   []string // "move p" or "found p", in order
}

func (f *fakeMatchNotifier) PartyMatched(_ context.Context, _, partyID string, _ json.RawMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.parties = append(f.parties, partyID)
	f.calls = append(f.calls, "move "+partyID)
	if partyID == "bad" {
		return errors.New("refused")
	}
	return nil
}

func (f *fakeMatchNotifier) MatchFound(_ context.Context, _, partyID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "found "+partyID)
	return nil
}

// SessionMatches moves every party of the match, and one that fails does not stop the others.
func TestSessionMatchesMovesEveryParty(t *testing.T) {
	n := &fakeMatchNotifier{}
	err := SessionMatches{Client: n}.Matched(context.Background(), "m", []string{"a", "bad", "c"}, nil)
	if err == nil || !slices.Equal(n.parties, []string{"a", "bad", "c"}) {
		t.Fatalf("moved %v with err %v, want all three tried and the failure reported", n.parties, err)
	}
}

// Each party's members are told match.found after the party is moved, and a party whose move
// failed is still told: the match is written, and the event only makes a client read sooner.
func TestSessionMatchesTellsEachPartyAfterMovingIt(t *testing.T) {
	n := &fakeMatchNotifier{}
	_ = SessionMatches{Client: n}.Matched(context.Background(), "m", []string{"a", "bad"}, nil)
	if want := []string{"move a", "found a", "move bad", "found bad"}; !slices.Equal(n.calls, want) {
		t.Fatalf("calls = %v, want %v", n.calls, want)
	}
}
