package store

import (
	"context"
	"log/slog"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/players"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// WithExperiments gives the ledger Session's read of the conditional experiments a player is
// enrolled in (design/37 §10.3), so a price or a reward of such an experiment resolves to the
// player's variant. Without it, those offers and tracks resolve to the values as written.
func (l *Ledger) WithExperiments(r players.ExperimentReader) *Ledger {
	l.experiments = r
	return l
}

// viewer is the rules.Viewer a price or a reward is resolved for.
func (l *Ledger) viewer(ctx context.Context, playerID uuid.UUID, now time.Time) rules.Viewer {
	return Viewer(ctx, l.experiments, playerID, now)
}

// Viewer builds the rules.Viewer for playerID at now. Session is asked at most once, and only
// when an offer or a track names a conditional experiment; a failure resolves to the values as
// written, the control's, and is logged.
func Viewer(ctx context.Context, src players.ExperimentReader, playerID uuid.UUID, now time.Time) rules.Viewer {
	v := rules.Viewer{PlayerID: playerID.String(), Now: now}
	if src == nil {
		return v
	}
	var (
		asked    bool
		variants map[string]string
	)
	v.Enrolled = func(exp string) string {
		if !asked {
			asked = true
			got, err := src.Experiments(ctx, playerID)
			if err != nil {
				slog.Default().WarnContext(ctx, "experiment assignments unavailable; resolving to the values as written",
					slog.Any("error", err))
			}
			variants = got
		}
		return variants[exp]
	}
	return v
}
