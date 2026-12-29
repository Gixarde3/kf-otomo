package formation

import "context"

// FailureNotifier is the Session call a timeout needs: tell each member of a party that its
// queue ended. *session.Client implements it.
type FailureNotifier interface {
	MatchFailed(ctx context.Context, partyID, reason string) error
}

// SessionTimeouts is the Timeouts this service runs with: a match.failed with reason timeout
// to each member, through Session's event route (03-matchmaker R15, §7.2).
type SessionTimeouts struct {
	Client FailureNotifier
}

// TimedOut satisfies Timeouts.
func (s SessionTimeouts) TimedOut(ctx context.Context, partyID string) error {
	if s.Client == nil {
		return nil
	}
	return s.Client.MatchFailed(ctx, partyID, reasonTimeout)
}
