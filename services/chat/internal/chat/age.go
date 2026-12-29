package chat

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// AgeGate is Session's answer about whether a player is restricted: a minor without a
// guardian's (or the platform's) consent, as the game recorded it in Session (design/41). It is
// an interface so the policy tests answer it directly; internal/session is the HTTP client.
type AgeGate interface {
	Restricted(ctx context.Context, playerID string) (bool, error)
}

// MinorPolicy is what CHAT_MINOR_POLICY says a restricted player may do.
type MinorPolicy string

const (
	// MinorPolicyOff asks nothing and restricts nobody: the behaviour chat had before the age
	// state existed, and the default.
	MinorPolicyOff MinorPolicy = "off"
	// MinorPolicyReadOnly lets a restricted player read their channels and refuses a send or a
	// typing update.
	MinorPolicyReadOnly MinorPolicy = "read_only"
	// MinorPolicyRefuse refuses a restricted player every channel: no read, no send.
	MinorPolicyRefuse MinorPolicy = "refuse"
)

// ParseMinorPolicy returns the policy a CHAT_MINOR_POLICY value names.
func ParseMinorPolicy(v string) (MinorPolicy, error) {
	switch MinorPolicy(v) {
	case "", MinorPolicyOff:
		return MinorPolicyOff, nil
	case MinorPolicyReadOnly, MinorPolicyRefuse:
		return MinorPolicy(v), nil
	}
	return "", fmt.Errorf("%q is not one of off, read_only, refuse", v)
}

// The two refusal codes of the age gate. Stable, like every other code here.
const (
	CodeChatRestricted      = "chat_restricted"
	CodeAgeStateUnavailable = "age_state_unavailable"
)

// defaultAgeCacheTTL is how long Session's answer about one player is reused.
const defaultAgeCacheTTL = 30 * time.Second

// EnableAgeGate turns the minor policy on: gate answers whether a player is restricted, and its
// answers are reused for ttl (zero or less means 30 s). With MinorPolicyOff, or a nil gate, the
// service never asks, which is how a deployment that sets nothing keeps today's behaviour.
func (s *Service) EnableAgeGate(gate AgeGate, policy MinorPolicy, ttl time.Duration) {
	if ttl <= 0 {
		ttl = defaultAgeCacheTTL
	}
	s.Age, s.MinorPolicy = gate, policy
	s.ageCache = newMemberCache(ttl, s.clock)
}

// ageAllows refuses a restricted player what the policy keeps from them. write is true for a
// send or a typing update, false for opening or reading a channel. It fails closed: when the
// policy is on and Session cannot answer, nobody is let through on a guess.
func (s *Service) ageAllows(ctx context.Context, playerID string, write bool) error {
	if s.Age == nil || s.MinorPolicy == "" || s.MinorPolicy == MinorPolicyOff {
		return nil
	}
	if !write && s.MinorPolicy != MinorPolicyRefuse {
		return nil
	}
	restricted, ok := s.ageCache.get(playerID)
	if !ok {
		var err error
		restricted, err = s.Age.Restricted(ctx, playerID)
		if err != nil {
			s.log().Error("age state unavailable; refusing", slog.String("player_id", playerID), slog.Any("error", err))
			return Refuse(503, CodeAgeStateUnavailable, "cannot check the player's age state right now")
		}
		s.ageCache.put(playerID, restricted)
	}
	if !restricted {
		return nil
	}
	if write {
		return Refuse(403, CodeChatRestricted, "chat is restricted for this player")
	}
	return Refuse(403, CodeChatRestricted, "chat is not available to this player")
}

// CheckWrite is the age gate for a write that is not a send, such as a typing update.
func (s *Service) CheckWrite(ctx context.Context, playerID string) error {
	return s.ageAllows(ctx, playerID, true)
}
