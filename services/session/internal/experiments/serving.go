package experiments

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/experiment"
)

// Serving a player their assignments when some experiments have an eligibility expression
// (design/37 §10.1, design/44 §2.4).
//
// An unconditional experiment puts a player in the variant their bucket owns, as everywhere. A
// conditional one is decided here, by the service that holds the player's facts:
//
//   - a player already enrolled (exposed) stays in the variant they were enrolled in for as long
//     as the experiment runs, whatever the expression says now: an expression such as
//     `player.days_since_signup < 1` chooses who enters, and a player must not leave a test the
//     day after they joined it;
//   - otherwise the expression is evaluated with the player's facts, inside the cost and time
//     limits of eligibility.go, and an eligible player is in the variant their bucket owns. An
//     expression that does not compile, or fails when it runs, admits nobody.

// eligibilities compiles a snapshot's expressions once, on first use.
type eligibilities struct {
	once     sync.Once
	compiled map[string]*experiment.Eligibility // nil entry: did not compile
}

func (s *Snapshot) eligibility(d experiment.Definition, log *slog.Logger) *experiment.Eligibility {
	s.elig.once.Do(func() {
		s.elig.compiled = map[string]*experiment.Eligibility{}
		for _, def := range s.Doc.Experiments {
			if !def.Conditional() {
				continue
			}
			e, err := experiment.CompileEligibility(def.Eligibility)
			if err != nil {
				if log != nil {
					log.Warn("experiment eligibility does not compile; the experiment admits nobody",
						slog.String("experiment", def.ID), slog.Any("error", err))
				}
				e = nil
			}
			s.elig.compiled[def.ID] = e
		}
	})
	return s.elig.compiled[d.ID]
}

// Facts is what Session knows about a player for an eligibility expression. Load is called at
// most once per request, and only when a conditional experiment needs it.
type Facts func(ctx context.Context) (experiment.Player, error)

// AssignmentsFor is the player's assignments at now. enrolled is the variant each experiment
// enrolled the player in (their first exposure); facts loads what an expression can see. With
// facts nil a conditional experiment serves only the players already enrolled in it.
func (s *Snapshot) AssignmentsFor(ctx context.Context, playerID string, now time.Time,
	enrolled map[string]string, facts Facts, log *slog.Logger) []experiment.Assignment {
	var (
		loaded bool
		player experiment.Player
		ok     bool
	)
	return experiment.Assignments(s.Doc, playerID, now, func(d experiment.Definition) string {
		if v := enrolled[d.ID]; v != "" && d.HasVariant(v) {
			return v
		}
		if facts == nil {
			return ""
		}
		if !loaded {
			loaded = true
			p, err := facts(ctx)
			if err != nil {
				if log != nil {
					log.Warn("experiment eligibility facts unavailable; the player enters no conditional experiment",
						slog.Any("error", err))
				}
			} else {
				player, ok = p, true
			}
		}
		if !ok {
			return ""
		}
		e := s.eligibility(d, log)
		if e == nil {
			return ""
		}
		admit, err := e.Eligible(player, now)
		if err != nil || !admit {
			return ""
		}
		return experiment.Assign(d, playerID)
	})
}

// PlayerFacts builds an expression's view of a player from what Session stores and what the
// request carries. country is "" because Session holds none; an expression that requires one
// admits nobody until a country is known.
func PlayerFacts(playerID string, createdAt time.Time, ext []byte, platform, clientVersion, channel string, now time.Time) experiment.Player {
	p := experiment.Player{
		ID:            playerID,
		Platform:      platform,
		ClientVersion: clientVersion,
		Channel:       channel,
	}
	if !createdAt.IsZero() && now.After(createdAt) {
		p.DaysSinceSignup = int64(now.Sub(createdAt) / (24 * time.Hour))
	}
	if len(ext) > 0 {
		var m map[string]any
		if json.Unmarshal(ext, &m) == nil {
			p.Ext = m
		}
	}
	return p
}
