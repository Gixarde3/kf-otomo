package store_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/economy"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

// claimCall is one Observe Economy was asked to record.
type claimCall struct {
	matchID string
	players []string
	endedAt time.Time
	source  string
}

// fakeEconomy is a ClaimEmitter that records its calls and can be told to fail, so a test can see
// how many claims left the service without running Economy.
type fakeEconomy struct {
	mu     sync.Mutex
	calls  []claimCall
	err    error // returned by every call while it is set
	nCalls int
}

func (f *fakeEconomy) Observe(_ context.Context, matchID string, players []string, endedAt time.Time, source string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nCalls++
	if f.err != nil {
		return f.err
	}
	f.calls = append(f.calls, claimCall{matchID: matchID, players: players, endedAt: endedAt, source: source})
	return nil
}

func (f *fakeEconomy) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeEconomy) last() claimCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func (f *fakeEconomy) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// newMatchStore opens the test database with the match tables emptied, so one test's pending claim
// is never swept by the next one's.
func newMatchStore(t *testing.T, emitter store.ClaimEmitter) (*store.Matches, *store.DB, context.Context) {
	t.Helper()
	db, ctx := testdb.Open(t)
	if _, err := db.Pool.Exec(ctx, `TRUNCATE match_record CASCADE`); err != nil {
		t.Fatalf("empty the match tables: %v", err)
	}
	return store.NewMatches(db, emitter), db, ctx
}

// rosterOfPlayers returns n fresh player ids.
func rosterOfPlayers(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = uuid.New().String()
	}
	return ids
}

// claimState is what the sweep's bookkeeping says about one match.
type claimState struct {
	endedAt   *time.Time
	claimedAt *time.Time
	attempts  int
	retryAt   *time.Time
	lastErr   *string
}

func readClaimState(t *testing.T, db *store.DB, matchID string) claimState {
	t.Helper()
	var s claimState
	err := db.Pool.QueryRow(context.Background(), `
		SELECT ended_at, claimed_at, claim_attempts, claim_retry_at, claim_last_error
		FROM match_record WHERE match_id = $1::uuid`, matchID).
		Scan(&s.endedAt, &s.claimedAt, &s.attempts, &s.retryAt, &s.lastErr)
	if err != nil {
		t.Fatalf("read the claim state: %v", err)
	}
	return s
}

// TestRegisterMatchIsIdempotentPerMatchAndRoster: the same match and roster twice writes nothing,
// in any order, and a different roster is a conflict rather than a merge.
func TestRegisterMatchIsIdempotentPerMatchAndRoster(t *testing.T) {
	m, _, ctx := newMatchStore(t, &fakeEconomy{})
	matchID := uuid.New().String()
	roster := rosterOfPlayers(4)

	first, err := m.Register(ctx, matchID, "allocator", roster)
	if err != nil || !first.Created {
		t.Fatalf("first registration: created=%v err=%v", first.Created, err)
	}
	if len(first.Players) != 4 {
		t.Fatalf("first registration roster = %v", first.Players)
	}

	second, err := m.Register(ctx, matchID, "allocator", roster)
	if err != nil || second.Created {
		t.Fatalf("replay: created=%v err=%v", second.Created, err)
	}

	// The same players in another order is the same roster.
	reordered := []string{roster[3], roster[0], roster[2], roster[1]}
	if third, err := m.Register(ctx, matchID, "allocator", reordered); err != nil || third.Created {
		t.Fatalf("reordered replay: created=%v err=%v", third.Created, err)
	}

	// One extra player is a different fact, and the roster is what a payout is built from.
	wider := append(append([]string{}, roster...), uuid.New().String())
	if _, err := m.Register(ctx, matchID, "allocator", wider); !errors.Is(err, store.ErrRosterConflict) {
		t.Fatalf("a wider roster: err = %v, want ErrRosterConflict", err)
	}
}

// TestRegisterMatchRefusesArgumentsThatCannotBeStored is the store's own guard: the API checks
// these first, and the store refuses them again so no other caller can write a match with no
// roster or no source.
func TestRegisterMatchRefusesArgumentsThatCannotBeStored(t *testing.T) {
	m := &store.Matches{} // no pool: every case below is refused before one is used
	for name, args := range map[string]struct {
		id, source string
		players    []string
	}{
		"no match id": {"", "allocator", []string{uuid.New().String()}},
		"no source":   {uuid.New().String(), "", []string{uuid.New().String()}},
		"no players":  {uuid.New().String(), "allocator", nil},
	} {
		if _, err := m.Register(context.Background(), args.id, args.source, args.players); !errors.Is(err, store.ErrInvalidMatch) {
			t.Errorf("%s: err = %v, want ErrInvalidMatch", name, err)
		}
	}
}

// TestEndUnknownMatchIsRefused: an id the platform never registered has no roster, so there is
// nothing to claim.
func TestEndUnknownMatchIsRefused(t *testing.T) {
	m, _, ctx := newMatchStore(t, &fakeEconomy{})
	if _, err := m.End(ctx, uuid.New().String()); !errors.Is(err, store.ErrMatchNotFound) {
		t.Fatalf("err = %v, want ErrMatchNotFound", err)
	}
}

// TestEndIsRecordedOnce: the second end answers with the first end's timestamp, the same roster,
// and says it was already ended. The end is a fact with a time, not a request that happened twice.
func TestEndIsRecordedOnce(t *testing.T) {
	m, db, ctx := newMatchStore(t, &fakeEconomy{})
	matchID := uuid.New().String()
	roster := rosterOfPlayers(2)
	if _, err := m.Register(ctx, matchID, "allocator", roster); err != nil {
		t.Fatal(err)
	}

	first, err := m.End(ctx, matchID)
	if err != nil {
		t.Fatal(err)
	}
	if first.AlreadyEnded || first.Claimed || first.MatchID != matchID || len(first.Players) != 2 {
		t.Fatalf("first end = %+v", first)
	}
	if first.EndedAt.IsZero() {
		t.Fatal("the first end recorded no time")
	}

	second, err := m.End(ctx, matchID)
	if err != nil {
		t.Fatal(err)
	}
	if !second.AlreadyEnded {
		t.Fatalf("second end = %+v, want AlreadyEnded", second)
	}
	if !second.EndedAt.Equal(first.EndedAt) {
		t.Fatalf("the second end moved the time: %v then %v", first.EndedAt, second.EndedAt)
	}

	state := readClaimState(t, db, matchID)
	if state.endedAt == nil || !state.endedAt.Equal(first.EndedAt) {
		t.Fatalf("stored ended_at = %v, want %v", state.endedAt, first.EndedAt)
	}
}

// TestClaimPendingEmitsOncePerMatch: one end, one claim, whatever the sweep is asked to do next.
// The claim carries the registered roster, the recorded source and the end's timestamp, because
// those are what Economy checks it against.
func TestClaimPendingEmitsOncePerMatch(t *testing.T) {
	fake := &fakeEconomy{}
	m, db, ctx := newMatchStore(t, fake)
	matchID := uuid.New().String()
	roster := rosterOfPlayers(3)
	if _, err := m.Register(ctx, matchID, "allocator", roster); err != nil {
		t.Fatal(err)
	}
	end, err := m.End(ctx, matchID)
	if err != nil {
		t.Fatal(err)
	}

	emitted, err := m.ClaimPending(ctx, 4)
	if err != nil || emitted != 1 {
		t.Fatalf("sweep: emitted=%d err=%v, want 1", emitted, err)
	}
	if fake.count() != 1 {
		t.Fatalf("%d claims emitted, want 1", fake.count())
	}
	call := fake.last()
	if call.matchID != matchID || call.source != "allocator" || !call.endedAt.Equal(end.EndedAt) {
		t.Fatalf("claim = %+v, want the registered match, source and end time", call)
	}
	if len(call.players) != 3 {
		t.Fatalf("claim roster = %v, want 3 players", call.players)
	}

	// Nothing is due a second time, so the next sweeps send nothing — including the sweeps that
	// follow a repeated end.
	for range 3 {
		if n, err := m.ClaimPending(ctx, 4); err != nil || n != 0 {
			t.Fatalf("a second sweep emitted %d (err %v), want 0", n, err)
		}
	}
	replay, err := m.End(ctx, matchID)
	if err != nil {
		t.Fatal(err)
	}
	if !replay.AlreadyEnded || !replay.Claimed {
		t.Fatalf("replay after the claim = %+v, want already ended and claimed", replay)
	}
	state := readClaimState(t, db, matchID)
	if state.claimedAt == nil || state.attempts != 1 || state.lastErr != nil {
		t.Fatalf("claim state = %+v, want claimed on the first attempt", state)
	}
	if fake.count() != 1 {
		t.Fatalf("%d claims emitted after the replay, want 1", fake.count())
	}
}

// TestClaimSurvivesACrashBetweenPersistAndEmit is the reason the sweep exists: a match end that was
// committed and then lost its process still has its claim sent, by the next process, because the
// pending row is the state and not a request in flight.
func TestClaimSurvivesACrashBetweenPersistAndEmit(t *testing.T) {
	dead := &fakeEconomy{}
	m, db, ctx := newMatchStore(t, dead)
	matchID := uuid.New().String()
	if _, err := m.Register(ctx, matchID, "allocator", rosterOfPlayers(2)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.End(ctx, matchID); err != nil {
		t.Fatal(err)
	}
	// No sweep ran: this is the process dying between the commit and the call.
	if dead.nCalls != 0 {
		t.Fatalf("the end emitted %d claims; it must persist only", dead.nCalls)
	}

	// A new process starts against the same database, with a working Economy.
	revived := &fakeEconomy{}
	next := store.NewMatches(db, revived)
	emitted, err := next.ClaimPending(ctx, 4)
	if err != nil || emitted != 1 {
		t.Fatalf("the sweep after the crash: emitted=%d err=%v, want 1", emitted, err)
	}
	if revived.count() != 1 || revived.last().matchID != matchID {
		t.Fatalf("claims after the crash = %+v", revived.calls)
	}
}

// TestClaimIsDeferredNotDroppedWhenEconomyIsUnavailable: a failure to record a claim leaves the
// match pending with a backoff and the reason kept, and the next sweep once the backoff has passed
// sends it. Nothing about an Economy outage may cost a player a reward.
func TestClaimIsDeferredNotDroppedWhenEconomyIsUnavailable(t *testing.T) {
	fake := &fakeEconomy{err: &economy.UnavailableError{Status: http.StatusBadGateway}}
	m, db, ctx := newMatchStore(t, fake)
	matchID := uuid.New().String()
	if _, err := m.Register(ctx, matchID, "allocator", rosterOfPlayers(2)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.End(ctx, matchID); err != nil {
		t.Fatal(err)
	}

	emitted, err := m.ClaimPending(ctx, 4)
	if emitted != 0 {
		t.Fatalf("emitted %d claims while Economy was down", emitted)
	}
	if !errors.Is(err, economy.ErrUnavailable) {
		t.Fatalf("err = %v, want it to carry ErrUnavailable so the sweep can log the class", err)
	}

	state := readClaimState(t, db, matchID)
	if state.claimedAt != nil {
		t.Fatal("the match was marked claimed without Economy recording it")
	}
	if state.attempts != 1 || state.retryAt == nil || !state.retryAt.After(time.Now()) || state.lastErr == nil {
		t.Fatalf("claim state after the failure = %+v, want one attempt, a future retry and the reason", state)
	}

	// Still inside the backoff: the sweep must not try again yet.
	if emitted, err := m.ClaimPending(ctx, 4); emitted != 0 || err != nil {
		t.Fatalf("a sweep inside the backoff emitted %d (err %v)", emitted, err)
	}
	if fake.nCalls != 1 {
		t.Fatalf("Economy was called %d times inside the backoff, want 1", fake.nCalls)
	}

	// The retry time passes and Economy answers: the same claim is sent and recorded.
	if _, err := db.Pool.Exec(ctx, `UPDATE match_record SET claim_retry_at = now() - interval '1 second' WHERE match_id = $1::uuid`, matchID); err != nil {
		t.Fatal(err)
	}
	fake.setErr(nil)
	emitted, err = m.ClaimPending(ctx, 4)
	if err != nil || emitted != 1 {
		t.Fatalf("the sweep after the backoff: emitted=%d err=%v, want 1", emitted, err)
	}
	state = readClaimState(t, db, matchID)
	if state.claimedAt == nil || state.attempts != 2 || state.lastErr != nil {
		t.Fatalf("claim state after the retry = %+v, want claimed on the second attempt", state)
	}
}

// TestClaimRefusalIsAlsoDeferred: a 4xx says the claim, the key or the role is wrong. It is not
// retried immediately — that would hide the fault behind a busy loop — and it is not dropped,
// because the alternative to a late claim is a reward nobody can pay.
func TestClaimRefusalIsAlsoDeferred(t *testing.T) {
	fake := &fakeEconomy{err: &economy.RefusedError{Status: http.StatusForbidden}}
	m, db, ctx := newMatchStore(t, fake)
	matchID := uuid.New().String()
	if _, err := m.Register(ctx, matchID, "allocator", rosterOfPlayers(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.End(ctx, matchID); err != nil {
		t.Fatal(err)
	}
	emitted, err := m.ClaimPending(ctx, 4)
	if emitted != 0 || !errors.Is(err, economy.ErrRefused) {
		t.Fatalf("sweep: emitted=%d err=%v, want a refusal and no claim", emitted, err)
	}
	state := readClaimState(t, db, matchID)
	if state.claimedAt != nil || state.retryAt == nil || state.lastErr == nil {
		t.Fatalf("claim state = %+v, want pending with a retry and the reason", state)
	}
}
