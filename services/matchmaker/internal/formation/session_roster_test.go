package formation

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
)

// fakePartyReader is Session as the roster sees it: one answer per party id, or the error that
// kept one from being read.
type fakePartyReader struct {
	rosters map[string]session.Roster
	errs    map[string]error
}

func (f fakePartyReader) Roster(ctx context.Context, partyID string) (session.Roster, error) {
	if err := f.errs[partyID]; err != nil {
		return session.Roster{}, err
	}
	return f.rosters[partyID], nil
}

// The read is passed through in Session's order, because that order is the party's own
// (longest-standing first) and it is what a match records.
func TestSessionRosterNamesThePlayersSessionReturns(t *testing.T) {
	partyID := uuid.New().String()
	players := []string{uuid.New().String(), uuid.New().String(), uuid.New().String()}
	r := SessionRoster{Client: fakePartyReader{rosters: map[string]session.Roster{
		partyID: {PartyID: partyID, LeaderID: players[0], Players: players, Size: len(players), Revision: 7},
	}}}

	got, err := r.Players(context.Background(), partyID)
	if err != nil {
		t.Fatalf("Players: %v", err)
	}
	if len(got) != len(players) {
		t.Fatalf("players = %v, want %v", got, players)
	}
	for i := range players {
		if got[i] != players[i] {
			t.Fatalf("players = %v, want %v in Session's order", got, players)
		}
	}
}

// Every contradiction between the party the roster describes and the ids it lists is refused:
// formation must not pick one of the two numbers and write a match from it.
func TestSessionRosterRefusesARosterThatContradictsItself(t *testing.T) {
	partyID := uuid.New().String()
	a, b := uuid.New().String(), uuid.New().String()
	for name, body := range map[string]session.Roster{
		"size disagrees with the ids": {PartyID: partyID, Players: []string{a}, Size: 2},
		"another party's id":          {PartyID: uuid.New().String(), Players: []string{a, b}, Size: 2},
		"the same player twice":       {PartyID: partyID, Players: []string{a, a}, Size: 2},
		"an empty player id":          {PartyID: partyID, Players: []string{a, ""}, Size: 2},
	} {
		t.Run(name, func(t *testing.T) {
			r := SessionRoster{Client: fakePartyReader{rosters: map[string]session.Roster{partyID: body}}}
			if _, err := r.Players(context.Background(), partyID); !errors.Is(err, ErrRosterMismatch) {
				t.Fatalf("Players = %v, want ErrRosterMismatch", err)
			}
		})
	}
}

// Session's own failure is passed through whole: formation reports a dissolved party or an
// unreachable Session from the class the client answered, not as a roster with no players.
func TestSessionRosterPassesTheClientErrorThrough(t *testing.T) {
	partyID := uuid.New().String()
	want := errors.New("session is unavailable")
	r := SessionRoster{Client: fakePartyReader{errs: map[string]error{partyID: want}}}

	_, err := r.Players(context.Background(), partyID)
	if !errors.Is(err, want) {
		t.Fatalf("Players = %v, want the client's error", err)
	}
}

// A SessionRoster built without a client cannot read anything, and says so rather than
// answering an empty party that formation would have to refuse later.
func TestSessionRosterNeedsAClient(t *testing.T) {
	if _, err := (SessionRoster{}).Players(context.Background(), uuid.New().String()); err == nil {
		t.Fatal("SessionRoster without a client answered a roster")
	}
}

// The leader comes with the players, so a peer-hosted match can name who leads it; a leader who is
// not among the players is dropped rather than offered to the Allocator as a host.
func TestSessionRosterNamesTheLeader(t *testing.T) {
	partyID := uuid.New().String()
	players := []string{uuid.New().String(), uuid.New().String()}
	r := SessionRoster{Client: fakePartyReader{rosters: map[string]session.Roster{
		partyID: {PartyID: partyID, LeaderID: players[1], Players: players, Size: len(players)},
	}}}
	got, leader, err := r.PlayersAndLeader(context.Background(), partyID)
	if err != nil || len(got) != 2 || leader != players[1] {
		t.Fatalf("PlayersAndLeader = %v, %q, %v; want the leader %q", got, leader, err, players[1])
	}

	r.Client = fakePartyReader{rosters: map[string]session.Roster{
		partyID: {PartyID: partyID, LeaderID: uuid.New().String(), Players: players, Size: len(players)},
	}}
	if _, leader, err = r.PlayersAndLeader(context.Background(), partyID); err != nil || leader != "" {
		t.Fatalf("a leader outside the party = %q, %v; want none", leader, err)
	}
}
