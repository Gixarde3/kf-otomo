package formation

import "context"

// Roster names the players a party holds. Session owns membership (design/19 §3), so this
// is a read from Session and never a request body: a caller that could name a party's
// players could put someone in a match they never queued for.
type Roster interface {
	// Players returns the party's player ids. An empty list is not an error — it means the
	// roster source knows of no players for that party, and the match is written without
	// match_player rows rather than refused.
	Players(ctx context.Context, partyID string) ([]string, error)
}

// LeaderRoster is a Roster that also names the party's leader. SessionRoster is one; formation
// uses it when the source offers it, so a peer-hosted match can tell the Allocator who leads the
// party (the host on a tie, design 31 §2), and a Roster without it (a test's fake) still works:
// its parties name no leader and the Allocator's tie-break falls to the lowest player id.
type LeaderRoster interface {
	Roster
	// PlayersAndLeader is Players plus the leader's player id ("" when Session names none).
	PlayersAndLeader(ctx context.Context, partyID string) (players []string, leaderID string, err error)
}

// NoRoster is a Roster that names no players. It is not the one the service runs with:
// SessionRoster reads members from Session and matchmaker.go wires it, because a match with no
// match_player rows is one no claim can be built from.
//
// It remains for a test that wants the failure mode, and for a caller assembling a worker by
// hand. A Worker given NoRoster refuses every attempt — each party queued with a size of at
// least one and NoRoster names none — and returns the claim, so the omission is loud rather
// than a match recorded with nobody in it. Inventing player ids to fill the table would be
// worse than refusing: match_player is the snapshot a claim and a repair are built from, and a
// fabricated roster would authorise a payout for players who were never in the match.
type NoRoster struct{}

// Players satisfies Roster and names nobody.
func (NoRoster) Players(ctx context.Context, partyID string) ([]string, error) {
	return nil, nil
}
