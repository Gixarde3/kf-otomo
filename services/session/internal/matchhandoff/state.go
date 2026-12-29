package matchhandoff

// State is where a match is in its life. The first four are the contract's; they map onto
// the Allocator's statuses in doc 14 as ready = reserved, live = active, and ended =
// ended.
type State string

const (
	StatePlacing   State = "placing"   // asked the transport; no answer yet
	StateReady     State = "ready"     // placed; credentials issued; waiting for players
	StateLive      State = "live"      // at least one player has joined
	StateEnded     State = "ended"     // over, with a reason
	StateCancelled State = "cancelled" // stopped by Otomo before it ended on its own
	StateFailed    State = "failed"    // could not be placed
)

// Terminal reports whether the match can no longer change.
func (s State) Terminal() bool {
	return s == StateEnded || s == StateCancelled || s == StateFailed
}

// Event is something that happens to a match.
type Event string

const (
	EventPlaced      Event = "placed"       // the transport granted a placement
	EventPlaceFailed Event = "place_failed" // the transport refused or did not answer
	EventJoined      Event = "joined"       // a client was admitted
	EventExpired     Event = "expired"      // the placement's time ran out with nobody joined
	EventEnded       Event = "ended"        // the game finished, or the server went away
	EventCancelled   Event = "cancelled"    // Otomo stopped it
)

// Next returns the state a match in state s moves to on event e, or the typed error that
// says why it cannot. It is the whole life of a match in one table:
//
//	placing   placed       → ready
//	placing   place_failed → failed
//	placing   cancelled    → cancelled
//	ready     joined       → live
//	ready     expired      → ended
//	ready     ended        → ended
//	ready     cancelled    → cancelled
//	live      joined       → live
//	live      ended        → ended
//	live      cancelled    → cancelled
//
// A terminal state accepts only a repeat of what put it there (a second cancel of a
// cancelled match, a second end of an ended one), which changes nothing: callbacks
// repeat, and a repeat must be harmless. Anything else is refused: match_cancelled for a
// cancelled match, match_ended for one that ended or failed. An event that makes no sense
// in a live state (placed twice, say) is an invalid request.
func Next(s State, e Event) (State, error) {
	switch s {
	case StatePlacing:
		switch e {
		case EventPlaced:
			return StateReady, nil
		case EventPlaceFailed:
			return StateFailed, nil
		case EventCancelled:
			return StateCancelled, nil
		}
	case StateReady:
		switch e {
		case EventJoined:
			return StateLive, nil
		case EventExpired, EventEnded:
			return StateEnded, nil
		case EventCancelled:
			return StateCancelled, nil
		}
	case StateLive:
		switch e {
		case EventJoined:
			return StateLive, nil
		case EventEnded:
			return StateEnded, nil
		case EventCancelled:
			return StateCancelled, nil
		}
	case StateEnded:
		if e == EventEnded || e == EventExpired {
			return StateEnded, nil
		}
		return s, newError(CodeMatchEnded, "the match has ended; %s is too late", e)
	case StateCancelled:
		if e == EventCancelled {
			return StateCancelled, nil
		}
		return s, newError(CodeMatchCancelled, "the match was cancelled; %s is too late", e)
	case StateFailed:
		if e == EventPlaceFailed {
			return StateFailed, nil
		}
		return s, newError(CodeMatchEnded, "the match could not be placed; %s is too late", e)
	}
	return s, invalidf("event %s does not apply to a match that is %s", e, s)
}

// CanReissue reports whether a credential may be issued again for a match in state s:
// only while it can still be joined, which is while it is ready or live. Otherwise it
// returns the typed error a caller answers with.
func CanReissue(s State) error {
	switch s {
	case StateReady, StateLive:
		return nil
	case StateCancelled:
		return newError(CodeMatchCancelled, "the match was cancelled; a credential cannot be reissued")
	case StateEnded, StateFailed:
		return newError(CodeMatchEnded, "the match is over; a credential cannot be reissued")
	default:
		return newError(CodeUnknownMatch, "the match is %s and has no placement to join yet", s)
	}
}

// MatchState is the state a match is left in when a step is refused with c. ok is false
// when c does not change the match's state (a refused credential leaves the match as it
// was). It is the contract's answer to "what state is it in after this failure?".
func (c Code) MatchState() (s State, ok bool) {
	switch c {
	case CodeNoCapacity, CodeTransportUnavailable:
		return StateFailed, true
	case CodeMatchCancelled:
		return StateCancelled, true
	case CodeMatchEnded:
		return StateEnded, true
	default:
		return "", false
	}
}
