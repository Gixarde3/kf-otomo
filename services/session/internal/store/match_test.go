package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/session/migrations"
)

const placementWithCredential = `{"transport":"otomo-udp","region":"ap-southeast-1",
 "endpoint":{"address":"play.example.com","port":27000},
 "credential":{"kind":"placement_claim","value":"eyJ.secret","expires_at":"2026-10-21T09:14:02Z"},
 "meta":{"protocol":"enet"}}`

func intp(n int) *int { return &n }

// matchParty makes a forming party of two, returning it and its members.
func matchParty(t *testing.T, db *DB) (*Party, string, string) {
	t.Helper()
	leader, m := player(t, db), player(t, db)
	if _, _, err := db.CreateParty(t.Context(), leader, 4, seedSettings); err != nil {
		t.Fatal(err)
	}
	p := join(t, db, leader, m)
	if _, _, err := db.SetReady(t.Context(), m, true); err != nil {
		t.Fatal(err)
	}
	p, err := db.PartyByID(t.Context(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	return p, leader, m
}

// TestMatchTransitionsFollowTheStateMachine is MS-3 and 03 §6.2: forming -> queued (at
// the party's revision) -> matched (with the match, never the credential) -> forming
// (match cleared, ready cleared), and queued -> forming; anything else is refused.
func TestMatchTransitionsFollowTheStateMachine(t *testing.T) {
	db := testDB(t)
	p, leader, _ := matchParty(t, db)
	ctx := t.Context()

	if _, _, err := db.TransitionParty(ctx, p.ID, Transition{From: StateForming, To: StateQueued, Revision: intp(p.Revision - 1)}); !errors.As(err, new(*RevisionMismatchError)) {
		t.Fatalf("enqueue at a stale revision = %v, want RevisionMismatchError", err)
	}
	queued, notices, err := db.TransitionParty(ctx, p.ID, Transition{From: StateForming, To: StateQueued, Revision: intp(p.Revision)})
	if err != nil || queued.State != StateQueued || queued.Revision != p.Revision+1 || len(notices) != 2 {
		t.Fatalf("forming -> queued = %+v, %d notices, %v", queued, len(notices), err)
	}

	for name, tr := range map[string]Transition{
		"forming -> matched skips the queue": {From: StateForming, To: StateMatched, MatchID: uuid.New().String(), Placement: json.RawMessage(`{}`)},
		"matched with no match":              {From: StateQueued, To: StateMatched},
		"forming with a match":               {From: StateQueued, To: StateForming, MatchID: uuid.New().String()},
		"launching is not ours":              {From: StateQueued, To: StateLaunching},
		"a placement that is not an object":  {From: StateQueued, To: StateMatched, MatchID: uuid.New().String(), Placement: json.RawMessage(`[1]`)},
	} {
		if _, _, err := db.TransitionParty(ctx, p.ID, tr); !errors.Is(err, ErrInvalidTransition) {
			t.Errorf("%s = %v, want ErrInvalidTransition", name, err)
		}
	}
	var conflict *StateConflictError
	if _, _, err := db.TransitionParty(ctx, p.ID, Transition{From: StateForming, To: StateQueued}); !errors.As(err, &conflict) || conflict.Current != StateQueued {
		t.Fatalf("a second enqueue = %v, want StateConflictError{queued}", err)
	}
	if _, _, err := db.TransitionParty(ctx, uuid.New().String(), Transition{From: StateForming, To: StateQueued}); !errors.Is(err, ErrPartyNotFound) {
		t.Fatalf("an unknown party = %v, want ErrPartyNotFound", err)
	}

	matchID := uuid.New().String()
	matched, _, err := db.TransitionParty(ctx, p.ID, Transition{From: StateQueued, To: StateMatched, MatchID: matchID,
		Placement: json.RawMessage(placementWithCredential)})
	if err != nil || matched.State != StateMatched || matched.MatchID != matchID {
		t.Fatalf("queued -> matched = %+v, %v", matched, err)
	}
	if strings.Contains(string(matched.MatchPlacement), "credential") || strings.Contains(string(matched.MatchPlacement), "eyJ") ||
		!strings.Contains(string(matched.MatchPlacement), "play.example.com") {
		t.Fatalf("stored placement = %s, want the descriptor without its credential", matched.MatchPlacement)
	}
	if got, err := db.GetParty(ctx, leader); err != nil || got.MatchID != matchID {
		t.Fatalf("GetParty while matched = %+v, %v", got, err)
	}

	back, _, err := db.TransitionParty(ctx, p.ID, Transition{From: StateMatched, To: StateForming})
	if err != nil || back.State != StateForming || back.MatchID != "" || back.MatchPlacement != nil {
		t.Fatalf("matched -> forming = %+v, %v", back, err)
	}
	for _, m := range back.Members {
		if m.Ready {
			t.Fatalf("a member is still ready after the match: %+v", m)
		}
	}
	if _, _, err := db.TransitionParty(ctx, p.ID, Transition{From: StateForming, To: StateQueued}); err != nil {
		t.Fatal(err)
	}
	if cancelled, _, err := db.TransitionParty(ctx, p.ID, Transition{From: StateQueued, To: StateForming}); err != nil || cancelled.State != StateForming {
		t.Fatalf("queued -> forming = %+v, %v", cancelled, err)
	}
}

// TestConcurrentTransitionsHaveOneWinner is G6: many concurrent transitions of one party
// produce exactly one winner, and every loser learns the state that won.
func TestConcurrentTransitionsHaveOneWinner(t *testing.T) {
	db := testDB(t)
	p, _, _ := matchParty(t, db)

	race := func(trs []Transition) (wins []Transition, losers int) {
		var (
			wg    sync.WaitGroup
			mu    sync.Mutex
			start = make(chan struct{})
		)
		for _, tr := range trs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, err := db.TransitionParty(t.Context(), p.ID, tr)
				mu.Lock()
				defer mu.Unlock()
				var conflict *StateConflictError
				switch {
				case err == nil:
					wins = append(wins, tr)
				case errors.As(err, &conflict):
					losers++
				default:
					t.Errorf("transition %s -> %s: %v", tr.From, tr.To, err)
				}
			}()
		}
		close(start)
		wg.Wait()
		return wins, losers
	}

	var enqueues []Transition
	for range 12 {
		enqueues = append(enqueues, Transition{From: StateForming, To: StateQueued})
	}
	if wins, losers := race(enqueues); len(wins) != 1 || losers != 11 {
		t.Fatalf("12 enqueues: %d won, %d lost; want exactly one winner", len(wins), losers)
	}

	// A match found racing a cancel: one of them, never both.
	var mixed []Transition
	for i := range 12 {
		if i%2 == 0 {
			mixed = append(mixed, Transition{From: StateQueued, To: StateMatched, MatchID: uuid.New().String(), Placement: json.RawMessage(`{"transport":"otomo-udp"}`)})
		} else {
			mixed = append(mixed, Transition{From: StateQueued, To: StateForming})
		}
	}
	wins, losers := race(mixed)
	if len(wins) != 1 || losers != 11 {
		t.Fatalf("match against cancel: %d won, %d lost; want exactly one winner", len(wins), losers)
	}
	after, err := db.PartyByID(t.Context(), p.ID)
	if err != nil || after.State != wins[0].To || after.MatchID != wins[0].MatchID {
		t.Fatalf("party after the race = %+v, want the winner's %s", after, wins[0].To)
	}
}

// TestQueuedAndMatchedLobbiesAreLocked extends the party_locked matrix (MS-3, G6):
// invites, accepts, settings, ready, kick, promote and launch are refused in both new
// states. Leaving a matched party is allowed, as in_game; leaving a queued party is
// refused, because the queue entry must be withdrawn first (03 R10) and that call lands
// with the client match API.
func TestQueuedAndMatchedLobbiesAreLocked(t *testing.T) {
	for _, state := range []string{StateQueued, StateMatched} {
		t.Run(state, func(t *testing.T) {
			db := testDB(t)
			leader, m, outsider, invitee := player(t, db), player(t, db), player(t, db), player(t, db)
			created, _, err := db.CreateParty(t.Context(), leader, 4, seedSettings)
			if err != nil {
				t.Fatal(err)
			}
			join(t, db, leader, m)
			pending, _, err := db.InviteToParty(t.Context(), leader, invitee, 4)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := db.TransitionParty(t.Context(), created.ID, Transition{From: StateForming, To: StateQueued}); err != nil {
				t.Fatal(err)
			}
			if state == StateMatched {
				if _, _, err := db.TransitionParty(t.Context(), created.ID, Transition{From: StateQueued, To: StateMatched,
					MatchID: uuid.New().String(), Placement: json.RawMessage(`{"transport":"otomo-udp"}`)}); err != nil {
					t.Fatal(err)
				}
			}
			p, err := db.GetParty(t.Context(), leader)
			if err != nil || p.State != state {
				t.Fatalf("GetParty = %+v, %v", p, err)
			}

			checks := map[string]error{}
			_, _, checks["invite"] = db.InviteToParty(t.Context(), leader, outsider, 4)
			_, _, checks["accept"] = db.AcceptInvite(t.Context(), invitee, pending.ID, 4)
			_, _, checks["settings"] = db.UpdatePartySettings(t.Context(), leader, map[string]string{"difficulty": "hard"}, p.Revision)
			_, _, checks["ready"] = db.SetReady(t.Context(), m, true)
			_, _, checks["kick"] = db.KickFromParty(t.Context(), leader, m, p.Revision)
			_, _, checks["promote"] = db.PromoteInParty(t.Context(), leader, m, p.Revision)
			_, _, _, _, checks["launch"] = db.StartLaunch(t.Context(), leader, p.Revision, nil)
			for name, err := range checks {
				if !errors.Is(err, ErrPartyLocked) {
					t.Errorf("%s while %s = %v, want ErrPartyLocked", name, state, err)
				}
			}

			after, _, err := db.LeaveParty(t.Context(), leader)
			switch state {
			case StateQueued:
				if !errors.Is(err, ErrPartyLocked) {
					t.Errorf("leave while queued = %+v, %v; want ErrPartyLocked", after, err)
				}
			case StateMatched:
				if err != nil || after.LeaderID != m || after.State != StateMatched {
					t.Errorf("leave while matched = %+v, %v; want m to lead and the state kept", after, err)
				}
			}
		})
	}
}

// The schema holds the two rules on its own: a credential is never stored, and a matched
// party always has its match.
func TestTheSchemaRefusesACredentialAndAMatchlessMatch(t *testing.T) {
	db := testDB(t)
	p, _, _ := matchParty(t, db)
	if _, err := db.Pool.Exec(t.Context(), `UPDATE party SET match_id = $2, match_placement = $3 WHERE party_id = $1`,
		p.ID, uuid.New().String(), []byte(placementWithCredential)); err == nil {
		t.Fatal("the schema stored a placement with a credential")
	}
	if _, err := db.Pool.Exec(t.Context(), `UPDATE party SET state = 'matched' WHERE party_id = $1`, p.ID); err == nil {
		t.Fatal("the schema accepted a matched party with no match")
	}
	if _, err := db.Pool.Exec(t.Context(), `UPDATE party SET match_id = $2 WHERE party_id = $1`, p.ID, uuid.New().String()); err == nil {
		t.Fatal("the schema accepted a match_id without a placement")
	}
}

// TestPartyMatchStateMigrationGoesDownAndUp runs 00006 down (a queued party returns to
// forming) and up again.
func TestPartyMatchStateMigrationGoesDownAndUp(t *testing.T) {
	db := testDB(t)
	p, _, _ := matchParty(t, db)
	if _, _, err := db.TransitionParty(t.Context(), p.ID, Transition{From: StateForming, To: StateQueued}); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("pgx", os.Getenv("SESSION_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownTo(sqlDB, ".", 5); err != nil {
		t.Fatalf("down to 5: %v", err)
	}
	if err := goose.Up(sqlDB, "."); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if got, err := db.PartyByID(t.Context(), p.ID); err != nil || got.State != StateForming {
		t.Fatalf("a queued party after down and up = %+v, %v; want forming", got, err)
	}
}

// TestPartyRosterReadsItsMembersExactly is the read a matchmaker fills a match from: the
// party, its leader, every member's player id in the order the party shows them, the
// count and the revision — and no player from anywhere else.
func TestPartyRosterReadsItsMembersExactly(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()

	leader, second, third := player(t, db), player(t, db), player(t, db)
	other, otherGuest := player(t, db), player(t, db)

	created, _, err := db.CreateParty(ctx, leader, 4, seedSettings)
	if err != nil {
		t.Fatal(err)
	}
	join(t, db, leader, second)
	join(t, db, leader, third)
	otherParty, _, err := db.CreateParty(ctx, other, 4, seedSettings)
	if err != nil {
		t.Fatal(err)
	}
	join(t, db, other, otherGuest)

	// The order is the party's own: longest-standing first, ties by player id. Comparing
	// against PartyByID rather than against the insertion order keeps the test about the
	// roster agreeing with the party, not about two timestamps not colliding.
	p, err := db.PartyByID(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]string, 0, len(p.Members))
	for _, m := range p.Members {
		want = append(want, m.PlayerID)
	}

	got, err := db.RosterByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("RosterByID: %v", err)
	}
	if got.PartyID != created.ID || got.LeaderID != leader || got.Revision != p.Revision {
		t.Fatalf("roster = %+v; want party %s, leader %s, revision %d", got, created.ID, leader, p.Revision)
	}
	if len(got.Players) != 3 || !slices.Equal(got.Players, want) {
		t.Fatalf("roster players = %v, want %v", got.Players, want)
	}

	// A second party's roster is its own members: the read is by party id, and a player is
	// in one party (party_member's primary key), so nothing leaks across.
	otherRoster, err := db.RosterByID(ctx, otherParty.ID)
	if err != nil {
		t.Fatalf("RosterByID(other): %v", err)
	}
	if len(otherRoster.Players) != 2 || !slices.Contains(otherRoster.Players, other) || !slices.Contains(otherRoster.Players, otherGuest) {
		t.Fatalf("the other party's roster = %v, want %s and %s", otherRoster.Players, other, otherGuest)
	}
	for _, id := range otherRoster.Players {
		if slices.Contains(got.Players, id) {
			t.Fatalf("%s is in two rosters: %v and %v", id, got.Players, otherRoster.Players)
		}
	}

	// Stable between reads.
	again, err := db.RosterByID(ctx, created.ID)
	if err != nil || !slices.Equal(again.Players, got.Players) {
		t.Fatalf("a second read = %v, %v; want the same list as %v", again, err, got.Players)
	}

	// A member leaving moves the roster and the revision together.
	if _, _, err := db.LeaveParty(ctx, third); err != nil {
		t.Fatalf("leave: %v", err)
	}
	after, err := db.RosterByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("RosterByID after the leave: %v", err)
	}
	if len(after.Players) != 2 || slices.Contains(after.Players, third) || after.Revision != got.Revision+1 {
		t.Fatalf("roster after a leave = %+v; want two players, no %s, revision %d", after, third, got.Revision+1)
	}

	// A party that does not exist is the one error, so the handler has one 404 to map.
	if _, err := db.RosterByID(ctx, uuid.New().String()); !errors.Is(err, ErrPartyNotFound) {
		t.Fatalf("an unknown party = %v, want ErrPartyNotFound", err)
	}
}
