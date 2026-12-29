package api

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
)

// fakeStates is Session's state route in memory: each party has a state, a move is conditional
// on From exactly as Session's is, and every move asked for is recorded.
type fakeStates struct {
	mu     sync.Mutex
	states map[string]string
	moves  []string
	err    error // answered instead of moving, when set
}

func (f *fakeStates) Transition(_ context.Context, partyID string, t session.Transition) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moves = append(f.moves, t.From+">"+t.To)
	if f.err != nil {
		return f.err
	}
	if f.states == nil {
		f.states = map[string]string{}
	}
	current := f.states[partyID]
	if current == "" {
		current = session.StateForming
	}
	if current != t.From {
		return &session.StateConflictError{Current: current}
	}
	f.states[partyID] = t.To
	return nil
}

func (f *fakeStates) state(partyID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.states[partyID]; s != "" {
		return s
	}
	return session.StateForming
}

// fakeTickets mints a numbered ticket per call, so a test can tell a fresh one from a repeat.
type fakeTickets struct {
	mu    sync.Mutex
	calls int
	asked [][2]string
	err   error
}

func (f *fakeTickets) Ticket(_ context.Context, matchID, playerID string) (allocation.Ticket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.asked = append(f.asked, [2]string{matchID, playerID})
	if f.err != nil {
		return allocation.Ticket{}, f.err
	}
	return allocation.Ticket{AllocationID: uuid.New().String(), Value: "claim-" + string(rune('0'+f.calls)),
		ExpiresAt: time.Date(2030, 1, 1, 0, 1, 0, 0, time.UTC)}, nil
}

// The client match API's acceptance criterion: a member who reconnects during a match is told the same match and
// the same placement every time, by the read and by the ticket route, and the ticket route mints
// a fresh credential for that member on each call. The read never carries one.
func TestReconnectDuringAMatchReturnsTheSamePlacement(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	tickets := &fakeTickets{}
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, Tickets: tickets}

	if status, body, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader); status != http.StatusCreated {
		t.Fatalf("enqueue: %d %v", status, body)
	}
	matchID := formMatchFor(t, q, roster.PartyID, roster.Players...)
	member := roster.Players[1]

	var reads []map[string]any
	for range 2 {
		status, got, raw := playerCall(t, MatchState(deps), http.MethodGet, matchURL(roster.PartyID), "", member)
		if status != http.StatusOK || got["state"] != StateInMatch {
			t.Fatalf("read: %d %v", status, got)
		}
		match := got["match"].(map[string]any)
		if v, present := match["credential"]; !present || v != nil {
			t.Fatalf("the read's credential = %v (present %v), want present and null: %s", v, present, raw)
		}
		reads = append(reads, match)
	}
	if !reflect.DeepEqual(reads[0], reads[1]) {
		t.Fatalf("two reads disagree: %v then %v", reads[0], reads[1])
	}

	var values []any
	for range 2 {
		status, got, _ := playerCall(t, MatchTicket(deps), http.MethodPost, PlayerTicketPath, "", member)
		if status != http.StatusOK {
			t.Fatalf("ticket: %d %v", status, got)
		}
		cred, _ := got["credential"].(map[string]any)
		if cred["kind"] != "placement_claim" || cred["value"] == nil || cred["expires_at"] == nil {
			t.Fatalf("credential = %v", got["credential"])
		}
		values = append(values, cred["value"])
		delete(got, "credential")
		placement := map[string]any{}
		for k, v := range reads[0] {
			if k != "credential" {
				placement[k] = v
			}
		}
		if !reflect.DeepEqual(got, placement) {
			t.Fatalf("the ticket's placement %v is not the read's %v", got, placement)
		}
	}
	if values[0] == values[1] {
		t.Errorf("two ticket calls answered the same credential %v; each must be minted fresh", values[0])
	}
	if tickets.calls != 2 || tickets.asked[0] != [2]string{matchID, member} {
		t.Errorf("minted %d times for %v, want twice for %s in %s", tickets.calls, tickets.asked, member, matchID)
	}
}

// The ticket route's refusals: a player in no match, a match that is over (by the queue or by the
// Allocator), an Allocator that cannot be asked, and a caller with no identity.
func TestTicketRefusals(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	tickets := &fakeTickets{}
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, Tickets: tickets}

	if status, body, _ := playerCall(t, MatchTicket(deps), http.MethodPost, PlayerTicketPath, "", leader); status != http.StatusNotFound || errorCode(body) != "no_match" {
		t.Fatalf("in no match: %d %q, want 404 no_match", status, errorCode(body))
	}
	if status, body, _ := playerCall(t, MatchTicket(deps), http.MethodPost, PlayerTicketPath, "", ""); status != http.StatusUnauthorized {
		t.Fatalf("no identity: %d %v, want 401", status, body)
	}

	if status, body, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader); status != http.StatusCreated {
		t.Fatalf("enqueue: %d %v", status, body)
	}
	formMatchFor(t, q, roster.PartyID, roster.Players...)

	tickets.err = &allocation.UnavailableError{Status: 503}
	if status, body, _ := playerCall(t, MatchTicket(deps), http.MethodPost, PlayerTicketPath, "", leader); status != http.StatusBadGateway || errorCode(body) != "allocator_unavailable" {
		t.Fatalf("allocator down: %d %q, want 502 allocator_unavailable", status, errorCode(body))
	}
	tickets.err = errors.Join(allocation.ErrMatchOver)
	if status, body, _ := playerCall(t, MatchTicket(deps), http.MethodPost, PlayerTicketPath, "", leader); status != http.StatusConflict || errorCode(body) != "match_ended" {
		t.Fatalf("allocation over: %d %q, want 409 match_ended", status, errorCode(body))
	}

	tickets.err = nil
	state, err := q.DB.PartyState(context.Background(), roster.PartyID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.DB.Pool.Exec(context.Background(), `UPDATE match SET status = 'ended' WHERE match_id = $1::uuid`, state.Match.MatchID); err != nil {
		t.Fatal(err)
	}
	calls := tickets.calls
	if status, body, _ := playerCall(t, MatchTicket(deps), http.MethodPost, PlayerTicketPath, "", leader); status != http.StatusConflict || errorCode(body) != "match_ended" {
		t.Fatalf("match over: %d %q, want 409 match_ended", status, errorCode(body))
	}
	if tickets.calls != calls {
		t.Error("a ticket was minted for a match that is over")
	}
}

// R3 and R5: a new entry moves the party forming → queued in Session with the caller's revision,
// a repeat moves nothing, and a stale revision is refused before anything is written.
func TestEnqueueMovesThePartyToQueued(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader) // revision 3
	states := &fakeStates{}
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, States: states}
	body := laneBody()

	stale := body[:len(body)-1] + `,"revision":2}`
	if status, got, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), stale, leader); status != http.StatusConflict || errorCode(got) != "revision_mismatch" {
		t.Fatalf("stale revision: %d %q, want 409 revision_mismatch", status, errorCode(got))
	}
	if st, _ := q.DB.PartyState(context.Background(), roster.PartyID); !st.Idle() || len(states.moves) != 0 {
		t.Fatalf("a stale revision queued the party (%+v) or moved it %v", st, states.moves)
	}

	current := body[:len(body)-1] + `,"revision":3}`
	for i, want := range []int{http.StatusCreated, http.StatusOK} {
		if status, got, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), current, leader); status != want {
			t.Fatalf("enqueue %d: %d %v, want %d", i, status, got, want)
		}
	}
	if len(states.moves) != 1 || states.moves[0] != "forming>queued" || states.state(roster.PartyID) != session.StateQueued {
		t.Fatalf("moves = %v, state %s; want one forming>queued", states.moves, states.state(roster.PartyID))
	}
}

// When Session refuses the move, the entry just written is withdrawn, so the queue never holds a
// party Session does not show as queued.
func TestEnqueueSessionRefusesWithdrawsTheEntry(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{&session.StateConflictError{Current: "launching"}, http.StatusConflict, "party_locked"},
		{&session.RevisionMismatchError{Current: 4}, http.StatusConflict, "revision_mismatch"},
		{&session.UnavailableError{Status: 503}, http.StatusServiceUnavailable, "queue_unavailable"},
	}
	for _, c := range cases {
		q := newPlayerQueue(t)
		leader := uuid.New().String()
		roster := partyOf(leader)
		deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, States: &fakeStates{err: c.err}}

		status, got, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader)
		if status != c.status || errorCode(got) != c.code {
			t.Errorf("%v: %d %q, want %d %q", c.err, status, errorCode(got), c.status, c.code)
		}
		if st, err := q.DB.PartyState(context.Background(), roster.PartyID); err != nil || !st.Idle() {
			t.Errorf("%v: the party is still queued (%+v, %v)", c.err, st, err)
		}
	}
}

// A party Session already shows as queued (an earlier move whose answer was lost) is not a
// refusal.
func TestEnqueueIntoAPartyAlreadyQueuedInSession(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	states := &fakeStates{states: map[string]string{roster.PartyID: session.StateQueued}}
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, States: states}
	if status, got, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader); status != http.StatusCreated {
		t.Fatalf("enqueue: %d %v, want 201", status, got)
	}
}

// The other half of the Done-when: cancels that race each other withdraw the party exactly once,
// and the party ends forming in Session (R9: the entry first, then the party).
func TestConcurrentCancelsWithdrawThePartyExactlyOnce(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	states := &fakeStates{}
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, States: states}
	if status, got, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader); status != http.StatusCreated {
		t.Fatalf("enqueue: %d %v", status, got)
	}

	const n = 8
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		cancelled int
		statuses  []int
	)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, got, _ := playerCall(t, CancelMatch(deps), http.MethodDelete, matchURL(roster.PartyID), "", leader)
			mu.Lock()
			defer mu.Unlock()
			statuses = append(statuses, status)
			if got["cancelled"] == true {
				cancelled++
			}
		}()
	}
	wg.Wait()
	for _, s := range statuses {
		if s != http.StatusOK {
			t.Fatalf("statuses = %v, want every cancel answered 200", statuses)
		}
	}
	if cancelled != 1 {
		t.Fatalf("%d cancels said they withdrew the party, want exactly 1", cancelled)
	}
	var count int
	if err := q.DB.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM queue_entry WHERE party_id = $1 AND status = 'cancelled'`, roster.PartyID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 || states.state(roster.PartyID) != session.StateForming {
		t.Fatalf("cancelled entries = %d, Session state %s; want one entry and forming", count, states.state(roster.PartyID))
	}
}

// A cancel whose party Session could not be told about says so, and a retry finishes it: the
// entry is already withdrawn, so the retry only makes the move.
func TestCancelThatCannotTellSessionIsRetried(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	states := &fakeStates{}
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, States: states}
	if status, got, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader); status != http.StatusCreated {
		t.Fatalf("enqueue: %d %v", status, got)
	}

	states.err = &session.UnavailableError{Status: 503}
	if status, got, _ := playerCall(t, CancelMatch(deps), http.MethodDelete, matchURL(roster.PartyID), "", leader); status != http.StatusBadGateway || errorCode(got) != "session_unavailable" {
		t.Fatalf("Session down: %d %q, want 502 session_unavailable", status, errorCode(got))
	}
	states.err = nil
	status, got, _ := playerCall(t, CancelMatch(deps), http.MethodDelete, matchURL(roster.PartyID), "", leader)
	if status != http.StatusOK || got["cancelled"] != false || states.state(roster.PartyID) != session.StateForming {
		t.Fatalf("retry: %d %v, state %s; want 200 cancelled=false and the party forming", status, got, states.state(roster.PartyID))
	}
}

// queue_timeout_at is enqueued_at plus the pool's max_wait (§7.1), or plus
// MATCHMAKER_QUEUE_MAX_WAIT when that is set.
func TestQueuedAnswerSaysWhenTheQueueTimesOut(t *testing.T) {
	for _, override := range []time.Duration{0, 20 * time.Second} {
		q := newPlayerQueue(t)
		leader := uuid.New().String()
		roster := partyOf(leader)
		deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, MaxWait: override}

		_, got, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader)
		want := 180 * time.Second
		if override > 0 {
			want = override
		}
		enqueued, err1 := time.Parse(time.RFC3339Nano, got["enqueued_at"].(string))
		timeout, err2 := time.Parse(time.RFC3339Nano, got["queue_timeout_at"].(string))
		if err1 != nil || err2 != nil || timeout.Sub(enqueued) != want {
			t.Errorf("override %s: enqueued %v, timeout %v; want %s apart", override, got["enqueued_at"], got["queue_timeout_at"], want)
		}
	}
}
