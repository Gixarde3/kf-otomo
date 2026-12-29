// Package reaper removes players from their party once they have stayed offline for
// OfflineGrace, so a party does not wait forever on someone who left, and a player who
// comes back after a long time starts at a table of their own rather than in a lobby
// that moved on without them. The last member to go disbands the party, as a leave does.
//
// "Offline" is presence's: no lease, so no heartbeat for 60 s. Each instance remembers
// since when it has seen a player offline; a restart only delays a removal by up to
// OfflineGrace. When several instances sweep at once, the first leave wins and the
// others find the player no longer in a party.
package reaper

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/presence"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

const (
	// OfflineGrace is how long a party member may stay offline before they are removed:
	// long enough to survive a crash and restart, short enough that friends are not
	// left waiting at the table.
	OfflineGrace = 5 * time.Minute
	// SweepInterval is how often party members' presence is checked.
	SweepInterval = time.Minute
)

// Parties is the part of the store the reaper uses. *store.DB implements it.
type Parties interface {
	PartyMembers(ctx context.Context) ([]string, error)
	LeaveParty(ctx context.Context, player string) (*store.Party, []store.Notice, error)
}

// Presence reads players' statuses. *presence.Service implements it.
type Presence interface {
	Statuses(ctx context.Context, players []string) (map[string]string, error)
}

// Publisher sends one event to a player's stream. *events.Client implements it.
type Publisher interface {
	Publish(ctx context.Context, playerID, typ string, payload any) (events.Event, error)
}

// Reaper sweeps parties for members who stay offline. Build it with New.
type Reaper struct {
	parties  Parties
	presence Presence
	pub      Publisher // nil: remaining members are not told
	log      *slog.Logger
	grace    time.Duration
	now      func() time.Time

	offlineSince map[string]time.Time
}

// New returns a Reaper with the default OfflineGrace.
func New(parties Parties, pres Presence, pub Publisher, log *slog.Logger) *Reaper {
	if log == nil {
		log = slog.Default()
	}
	return &Reaper{
		parties: parties, presence: pres, pub: pub, log: log,
		grace: OfflineGrace, now: time.Now,
		offlineSince: map[string]time.Time{},
	}
}

// Sweep checks every party member once and removes those offline for OfflineGrace or
// longer. It returns the players it removed.
func (r *Reaper) Sweep(ctx context.Context) []string {
	members, err := r.parties.PartyMembers(ctx)
	if err != nil {
		r.log.Warn("party reaper: members unreadable", slog.Any("error", err))
		return nil
	}
	if len(members) == 0 {
		clear(r.offlineSince)
		return nil
	}
	statuses, err := r.presence.Statuses(ctx, members)
	if err != nil {
		// Without presence nobody can be judged offline; try again next sweep.
		r.log.Warn("party reaper: presence unreadable", slog.Any("error", err))
		return nil
	}

	now := r.now()
	seen := make(map[string]bool, len(members))
	var removed []string
	for _, player := range members {
		seen[player] = true
		if statuses[player] != presence.StatusOffline {
			delete(r.offlineSince, player)
			continue
		}
		since, ok := r.offlineSince[player]
		if !ok {
			r.offlineSince[player] = now
			continue
		}
		if now.Sub(since) < r.grace {
			continue
		}
		_, notices, err := r.parties.LeaveParty(ctx, player)
		if err != nil && !errors.Is(err, store.ErrNotInParty) {
			r.log.Warn("party reaper: leave failed", slog.String("player_id", player), slog.Any("error", err))
			continue
		}
		delete(r.offlineSince, player)
		if err == nil {
			removed = append(removed, player)
			r.publish(ctx, notices)
		}
	}
	// Forget players who are no longer in any party.
	for player := range r.offlineSince {
		if !seen[player] {
			delete(r.offlineSince, player)
		}
	}
	if len(removed) > 0 {
		r.log.Info("party reaper: removed offline players", slog.Int("count", len(removed)))
	}
	return removed
}

// Run sweeps every SweepInterval until ctx ends.
func (r *Reaper) Run(ctx context.Context) {
	t := time.NewTicker(SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Sweep(ctx)
		}
	}
}

func (r *Reaper) publish(ctx context.Context, notices []store.Notice) {
	if r.pub == nil {
		return
	}
	for _, n := range notices {
		if _, err := r.pub.Publish(ctx, n.PlayerID, n.Type, n.Payload); err != nil {
			r.log.Warn("event not published", slog.String("type", n.Type), slog.Any("error", err))
		}
	}
}
