package formation

import (
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// These tests run formation's roster path against the real Postgres: the players a Session
// answers with are the rows match_player holds, and a read that fails leaves none of them
// behind. They skip without MATCHMAKER_TEST_DATABASE_URL.

// rosterWorker is the production shape of the worker minus the network: the queue is Postgres,
// the placement is the no-op, and the roster is whatever the test says Session answered.
func rosterWorker(db *store.DB, roster Roster, pool string) *Worker {
	return &Worker{
		Queue:     db,
		Placement: Unplaced{Region: "default"},
		Roster:    roster,
		Rules:     poolsOf(4, pool),
		ClaimTTL:  30 * time.Second,
		Metrics:   NewMetrics(),
		Logger:    quietLogger(),
	}
}

// The match records exactly the players its parties hold: four rows for two parties of two, with
// the ids Session named — not the eight slots the policy has, and not a padded or trimmed list.
func TestWorkerWritesThePlayersItsRosterNames(t *testing.T) {
	q, _, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}

	first := enqueueParty(t, q, ctx, pool, 2)
	second := enqueueParty(t, q, ctx, pool, 2)

	want := map[string][]string{
		first.PartyID:  {uuid.New().String(), uuid.New().String()},
		second.PartyID: {uuid.New().String(), uuid.New().String()},
	}
	at := rosterWorker(q.DB, &partyRoster{players: want}, pool).Attempt(ctx, lane)
	if at.Outcome != OutcomeFormed {
		t.Fatalf("outcome = %s (%s), want formed", at.Outcome, at.Reason)
	}
	if at.Players != 4 {
		t.Fatalf("attempt reports %d players, want 4", at.Players)
	}

	if n := countRows(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1`, pool); n != 1 {
		t.Fatalf("matches = %d, want 1", n)
	}
	if n := countRows(t, q.DB, `SELECT player_count FROM match WHERE match_id = $1::uuid`, at.MatchID); n != 4 {
		t.Fatalf("match.player_count = %d, want 4", n)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match_player WHERE match_id = $1::uuid`, at.MatchID); n != 4 {
		t.Fatalf("match_player rows = %d, want 4", n)
	}
	if n := countRows(t, q.DB, `SELECT count(DISTINCT player_id) FROM match_player WHERE match_id = $1::uuid`, at.MatchID); n != 4 {
		t.Fatalf("distinct match_player rows = %d, want 4", n)
	}
	// Party by party, the rows are exactly the ids the roster answered for that party.
	for partyID, players := range want {
		for _, playerID := range players {
			if n := countRows(t, q.DB, `SELECT count(*) FROM match_player
				WHERE match_id = $1::uuid AND party_id = $2::uuid AND player_id = $3::uuid`,
				at.MatchID, partyID, playerID); n != 1 {
				t.Fatalf("match_player has no row for party %s player %s", partyID, playerID)
			}
		}
	}
	for _, e := range []store.Entry{first, second} {
		if got := readStatus(t, q.DB, e.EntryID); got != store.StatusMatched {
			t.Fatalf("entry %s = %q, want matched", e.EntryID, got)
		}
	}
}

// A roster read that fails fails the formation: no match, no groups, no players, and the claim
// goes straight back to the queue rather than waiting for it to expire.
func TestWorkerWritesNothingWhenARosterReadFails(t *testing.T) {
	q, _, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}

	first := enqueueParty(t, q, ctx, pool, 2)
	second := enqueueParty(t, q, ctx, pool, 2)

	roster := &partyRoster{
		players: map[string][]string{
			first.PartyID: {uuid.New().String(), uuid.New().String()},
		},
		errs: map[string]error{
			second.PartyID: errors.New("session is unavailable"),
		},
	}
	at := rosterWorker(q.DB, roster, pool).Attempt(ctx, lane)
	if at.Outcome != OutcomeError {
		t.Fatalf("outcome = %s, want error", at.Outcome)
	}
	if at.Reason == "" {
		t.Fatal("a failed roster read must carry its reason")
	}

	if n := countRows(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1`, pool); n != 0 {
		t.Fatalf("matches = %d, want 0 after a failed roster read", n)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match_group WHERE queue_entry_id IN ($1::uuid, $2::uuid)`,
		first.EntryID, second.EntryID); n != 0 {
		t.Fatalf("match_group rows = %d, want 0", n)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match_player WHERE match_id = $1::uuid`, at.MatchID); n != 0 {
		t.Fatalf("match_player rows = %d, want 0", n)
	}
	for _, e := range []store.Entry{first, second} {
		if got := readStatus(t, q.DB, e.EntryID); got != store.StatusQueued {
			t.Fatalf("entry %s = %q, want queued: a failed formation returns its claim", e.EntryID, got)
		}
		if got := readMatchID(t, q.DB, e.EntryID); got != "" {
			t.Fatalf("entry %s points at match %q, want none", e.EntryID, got)
		}
		if n := countRows(t, q.DB, `SELECT count(*) FROM queue_entry WHERE entry_id = $1::uuid AND claim_match_id IS NOT NULL`, e.EntryID); n != 0 {
			t.Fatalf("entry %s is still claimed", e.EntryID)
		}
	}
}

// A roster that disagrees with the party size fails the formation the same way: the mismatch is
// not written, so match_player never holds a list that had to be adjusted to fit.
func TestWorkerRefusesARosterThatDisagreesWithThePartySize(t *testing.T) {
	q, _, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()
	lane := store.Lane{PoolID: pool, SettingsKey: "mode=standard"}

	first := enqueueParty(t, q, ctx, pool, 2)
	second := enqueueParty(t, q, ctx, pool, 2)

	roster := &partyRoster{players: map[string][]string{
		first.PartyID:  {uuid.New().String(), uuid.New().String()},
		second.PartyID: {uuid.New().String()},
	}}
	at := rosterWorker(q.DB, roster, pool).Attempt(ctx, lane)
	if at.Outcome != OutcomeError || !strings.Contains(at.Reason, ErrRosterMismatch.Error()) {
		t.Fatalf("outcome = %s (%s), want a roster mismatch", at.Outcome, at.Reason)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match WHERE pool_id = $1`, pool); n != 0 {
		t.Fatalf("matches = %d, want 0", n)
	}
	if n := countRows(t, q.DB, `SELECT count(*) FROM match_player WHERE match_id = $1::uuid`, at.MatchID); n != 0 {
		t.Fatalf("match_player rows = %d, want 0", n)
	}
	for _, e := range []store.Entry{first, second} {
		if got := readStatus(t, q.DB, e.EntryID); got != store.StatusQueued {
			t.Fatalf("entry %s = %q, want queued", e.EntryID, got)
		}
	}
}

// Against Postgres: a dissolved party at the head of its lane is withdrawn on the first pass, and
// the lane forms on the next from the parties behind it (#199).
func TestALaneWithADissolvedPartyFormsAgain(t *testing.T) {
	q, _, ctx := newFormationQueue(t)
	pool := "pool-" + uuid.New().String()

	gone := enqueueParty(t, q, ctx, pool, 2)
	first := enqueueParty(t, q, ctx, pool, 2)
	second := enqueueParty(t, q, ctx, pool, 2)
	// The lane is the one the entries were queued into, not a spelling of it: an attempt on a lane
	// with no entry claims nothing, withdraws nothing and still does not form.
	lane := gone.Lane()
	roster := &partyRoster{
		players: map[string][]string{
			first.PartyID:  {uuid.New().String(), uuid.New().String()},
			second.PartyID: {uuid.New().String(), uuid.New().String()},
		},
		errs: map[string]error{gone.PartyID: &session.PartyNotFoundError{PartyID: gone.PartyID}},
	}
	w := rosterWorker(q.DB, roster, pool)

	if at := w.Attempt(ctx, lane); at.Outcome == OutcomeFormed {
		t.Fatalf("formed a match with a party that does not exist (%s)", at.Reason)
	} else if at.Outcome != OutcomeError {
		t.Fatalf("first attempt = %s (%s), want it to fail on the roster it could not read", at.Outcome, at.Reason)
	}
	if got := readStatus(t, q.DB, gone.EntryID); got != store.StatusCancelled {
		t.Fatalf("dissolved party's entry = %q, want cancelled", got)
	}

	at := w.Attempt(ctx, lane)
	if at.Outcome != OutcomeFormed {
		t.Fatalf("second attempt = %s (%s), want formed from the parties behind it", at.Outcome, at.Reason)
	}
	for _, e := range []store.Entry{first, second} {
		if got := readStatus(t, q.DB, e.EntryID); got != store.StatusMatched {
			t.Fatalf("entry %s = %q, want matched", e.EntryID, got)
		}
	}
}
