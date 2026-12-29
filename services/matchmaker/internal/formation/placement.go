package formation

import (
	"context"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// Party is one party formation offers for a match: its id, its size as the entry
// snapshotted it, and the players a Roster named.
type Party struct {
	PartyID   string
	PartySize int
	PlayerIDs []string
	// LeaderID is the party's leader as Session named it ("" when the roster source names none).
	LeaderID string
}

// ReserveRequest is what formation asks for: a server for this match, the parties it
// holds and the players in it.
//
// It is deliberately the whole match and not one party per call. design/19 MA-2 gives the
// Allocator one reservation per match (`POST /internal/matches`), because a server holds a
// match: reserving per party would let two calls land on two servers and one match be split
// between them.
type ReserveRequest struct {
	MatchID string
	// Lane is the lane the match was filled in: the anchor's own, or the one it expanded into.
	Lane store.Lane
	// Transport is the match's pool's transport, from matchmaking.rules (§8.1).
	Transport string
	Parties   []Party
	// Region is where the match is to be played (design/43); empty is the Allocator's own.
	Region string
}

// Players is every player in the request, in party order.
func (r ReserveRequest) Players() []string {
	var players []string
	for _, p := range r.Parties {
		players = append(players, p.PlayerIDs...)
	}
	return players
}

// LeaderID is who leads the match for host selection: the leader of its first party, the one that
// waited longest (a party that starts its own mission is a match of one party). The Allocator gives
// a peer-hosted match's tie to this player (design 31 §2). "" when the parties name no leader.
func (r ReserveRequest) LeaderID() string {
	for _, p := range r.Parties {
		if p.LeaderID != "" {
			return p.LeaderID
		}
	}
	return ""
}

// PlayerCount is the size of the match the request reserves for: the parties' sizes added up.
//
// It is the sizes and not len(Players()) on purpose. The size is what the queue entry was
// admitted with and what the Allocator must find room for; the roster is read afterwards, must
// agree with it player for player (formation refuses the attempt otherwise), and is what the
// match records. A reservation that asked for a zero-player match would be refused, or worse,
// would take a server too small for the parties already claimed for it.
func (r ReserveRequest) PlayerCount() int {
	players := 0
	for _, p := range r.Parties {
		players += p.PartySize
	}
	return players
}

// Placement holds a game server for a match that is otherwise ready, and hands it back when the
// match cannot be written.
//
// It is an interface because the two halves fail differently and the worker has to be right about
// both: Reserve failing returns the parties to the queue, and a reservation that was made but
// whose match was not written has to be released or it leaks a server until it expires. Placer is
// the implementation that ships, calling the Allocator's `POST /internal/matches`; Unplaced is the
// no-op the worker falls back to when nothing is wired.
type Placement interface {
	Reserve(ctx context.Context, req ReserveRequest) (store.Placement, error)
	// Release ends a reservation whose match will not be written. It is best-effort and answers
	// nothing: it runs on a path that is already returning an error, and a release that failed
	// must not become the reason reported for a match that was never formed.
	Release(ctx context.Context, allocationID string)
}

// Unplaced is the Placement that reserves nothing and describes a match that is waiting for a
// server: the match is written reserving, with no allocation_id, no descriptor, the request's
// transport and the region it is configured for.
//
// It is what a Worker uses when its Placement is nil, which is the state a test or a caller
// assembling a worker by hand may be in. In deployment Placer is wired, so a match formed here is
// not playable: the parties are taken out of the queue and recorded together, and the match waits
// for a reservation that nothing is going to make.
type Unplaced struct {
	// Region is the region the lane belongs to.
	Region string
}

// Reserve satisfies Placement. It always succeeds: a no-op placement that failed would
// keep every party queued forever. The transport is the request's, which is the pool's.
func (u Unplaced) Reserve(ctx context.Context, req ReserveRequest) (store.Placement, error) {
	transport, region := req.Transport, u.Region
	if transport == "" {
		transport = "otomo-udp"
	}
	if region == "" {
		region = "default"
	}
	return store.Placement{Transport: transport, Region: region}, nil
}

// Release satisfies Placement: there is nothing reserved, so there is nothing to hand back.
func (u Unplaced) Release(ctx context.Context, allocationID string) {}
