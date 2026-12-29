package matchhandoff

import "context"

// Module is a transport as Session and the Allocator see it (doc 22 §3.1): a way to place
// a match and to stop one. The Gameplay Proxy is the reference implementation; a team
// that brings its own wire implements this, in process or behind an HTTP adapter.
//
// A module places a match; it does not mint credentials. The Allocator mints a credential
// for each member and puts them in the PlaceRequest, so no transport can place a player
// twice (doc 22 §2.2, "no ticket without a placement").
type Module interface {
	// Capabilities lists what this module can do beyond placing.
	Capabilities() []Capability

	// Place puts the match somewhere. It is idempotent on MatchID: the same request again
	// returns the same placement, and the same MatchID with different members is
	// ErrConflict. A match it cannot place is ErrNoCapacity, or ErrTransportUnavailable if
	// it could not tell.
	Place(ctx context.Context, req PlaceRequest) (Placement, error)

	// Cancel stops a match Otomo no longer wants. It is idempotent, and ErrUnknownMatch
	// for a match the module never placed.
	Cancel(ctx context.Context, matchID, reason string) error

	// Revoke removes one player from a match at the wire. Only a module with CapRevoke
	// does anything; others return ErrInvalidRequest.
	Revoke(ctx context.Context, matchID, playerID string) error

	// Health reports whether the module can place matches now.
	Health(ctx context.Context) (Health, error)
}

// Gate is the join side of a transport: the check a client passes before it is in a
// match. It is the transport or the game server behind it, and it
// is the security boundary: Session and the Allocator never admit anyone themselves.
type Gate interface {
	// Admit checks the credential and, if it is good, admits the player. Its refusals,
	// each a typed *Error:
	//
	//	claim_invalid      forged, malformed or unknown
	//	claim_expired      genuine but past its expiry
	//	claim_reused       genuine but already used to join
	//	claim_refused      genuine and current, but for another target or region, or the
	//	                   player is not in the match (or was revoked)
	//	match_cancelled    the match was cancelled
	//	match_ended        the match is over
	//
	// A refusal leaves the match as it was. The successful Admission carries the loadout
	// snapshot the match holds for this player.
	Admit(ctx context.Context, credential Credential) (Admission, error)
}

// Issuer mints a credential for a player of a live match: the Allocator's side of a
// reissue. The match must be ready or live; otherwise it is
// ErrMatchCancelled, ErrMatchEnded or ErrUnknownMatch, which Session reports as 410, 410
// and 404.
type Issuer interface {
	Issue(ctx context.Context, matchID, playerID string) (Credential, error)
}

// Reporter is how a transport tells Session what happens at the wire (doc 22 §3.1:
// "informed by the wire"). A module without CapJoinReports or CapEndReports never calls
// the matching method, and Session must not wait for it. Both are idempotent.
type Reporter interface {
	Joined(ctx context.Context, matchID, playerID string) error
	Ended(ctx context.Context, matchID, reason string) error
}

// EndReasonHostLost is the end reason of a peer-hosted match whose host left and did not come
// back inside the resume window (design 31 §4). The match outcome is abandoned, never ended:
// nothing becomes due from it.
const EndReasonHostLost = "host_lost"

// HostReporter is the optional addition of a module with CapHostReports (design 31 §4): the
// host leg went silent and the resume window started. It is not terminal — the match stays
// live, and it ends through Reporter.Ended with EndReasonHostLost if the host does not return,
// or the host's return is a repeated, harmless Reporter.Joined. Idempotent.
type HostReporter interface {
	HostLost(ctx context.Context, matchID, playerID, cause string) error
}
