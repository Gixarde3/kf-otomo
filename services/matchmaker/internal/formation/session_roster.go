package formation

import (
	"context"
	"errors"
	"fmt"

	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
)

// ErrRosterMismatch is the error for a roster that contradicts the party it describes: a
// player named twice, an empty player id, a body whose count disagrees with the ids it lists,
// a party answered under another id, or a roster that names a different number of players than
// the queue entry's party_size. Formation refuses all of them rather than trimming or padding:
// a match records exactly the players Session named, and a count that had to be adjusted to
// fit is a party whose membership moved between the enqueue and the formation.
var ErrRosterMismatch = errors.New("the roster contradicts the party's size")

// PartyReader is the Session read a roster needs: one party's members, or the error that kept
// them from being read. *session.Client implements it, and so does a test's fake.
type PartyReader interface {
	Roster(ctx context.Context, partyID string) (session.Roster, error)
}

// SessionRoster is the Roster this service runs with: it reads a party's members from
// Session's internal roster route.
//
// It is a Roster and not a request body for the reason the interface exists: Session owns
// membership (design/19 §3), so the matchmaker can learn who was in a party only by asking the
// service that holds the fact. A queue entry carries no player identity.
//
// Players is safe to call concurrently for different parties — it holds no state, and
// *session.Client is an http.Client with no shared mutable field — which is what lets formation
// read a match's parties at once instead of one timeout after another.
type SessionRoster struct {
	Client PartyReader
}

// Players returns the party's players in the order Session names them, which is the party's
// own order (longest-standing first). An empty party is an error here even though the Roster
// interface allows an empty list: a party that queued with a size of at least one and comes
// back with no members is a contradiction formation must not write.
func (r SessionRoster) Players(ctx context.Context, partyID string) ([]string, error) {
	players, _, err := r.PlayersAndLeader(ctx, partyID)
	return players, err
}

// PlayersAndLeader is Players plus the party's leader as Session names it. A leader who is not
// among the players is dropped (""), so a peer-hosted match never asks to be hosted by someone
// who is not in it.
func (r SessionRoster) PlayersAndLeader(ctx context.Context, partyID string) ([]string, string, error) {
	if r.Client == nil {
		return nil, "", errors.New("read a roster: no Session client is wired")
	}
	got, err := r.Client.Roster(ctx, partyID)
	if err != nil {
		return nil, "", err
	}
	if got.PartyID != "" && got.PartyID != partyID {
		return nil, "", fmt.Errorf("%w: asked for party %s and Session answered for %s", ErrRosterMismatch, partyID, got.PartyID)
	}
	if got.Size != len(got.Players) {
		return nil, "", fmt.Errorf("%w: party %s says %d players and names %d", ErrRosterMismatch, partyID, got.Size, len(got.Players))
	}
	seen := make(map[string]struct{}, len(got.Players))
	players := make([]string, 0, len(got.Players))
	for _, playerID := range got.Players {
		if playerID == "" {
			return nil, "", fmt.Errorf("%w: party %s names an empty player id", ErrRosterMismatch, partyID)
		}
		if _, dup := seen[playerID]; dup {
			// Session refuses to serve this (a 500 rather than a roster with a member invented
			// or dropped), so reaching it means something between the two services rewrote the
			// body. Either way, a roster that lists a player twice is not a party.
			return nil, "", fmt.Errorf("%w: party %s names player %s twice", ErrRosterMismatch, partyID, playerID)
		}
		seen[playerID] = struct{}{}
		players = append(players, playerID)
	}
	leader := got.LeaderID
	if _, ok := seen[leader]; !ok {
		leader = ""
	}
	return players, leader, nil
}
