package formation

import (
	"context"
	"encoding/json"
	"errors"
)

// MatchNotifier is the Session calls a written match needs: move one party into it, then tell
// that party's members. *session.Client implements it.
type MatchNotifier interface {
	PartyMatched(ctx context.Context, matchID, partyID string, placement json.RawMessage) error
	MatchFound(ctx context.Context, matchID, partyID string) error
}

// SessionMatches is the Found this service runs with: each party of a written match moves
// queued → matched in Session, with the match id and the Allocator's descriptor, and each of its
// members is then sent one match.found (03-matchmaker §4 step 7, §7.3; design/19 step 4).
type SessionMatches struct {
	Client MatchNotifier
}

// Matched satisfies Found. Every party is tried, and its members are told even when the move
// could not be made: the match is written either way, and the event only makes a client read
// GET /api/player/match sooner. The errors are joined.
func (s SessionMatches) Matched(ctx context.Context, matchID string, parties []string, placement json.RawMessage) error {
	if s.Client == nil {
		return nil
	}
	var errs []error
	for _, partyID := range parties {
		if err := s.Client.PartyMatched(ctx, matchID, partyID, placement); err != nil {
			errs = append(errs, err)
		}
		if err := s.Client.MatchFound(ctx, matchID, partyID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
