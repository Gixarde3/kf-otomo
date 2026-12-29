// Package repair is the Matchmaker's repair pass (03-matchmaker §9, R20; design/19 MM-6): the
// loop that asks the Allocator what it holds instead of assuming, and converges what this service
// has written with what is true.
//
// It asks two questions, both from rows, so a crash between asking and acting loses nothing:
//
//   - A formation that did not write its match may have left a server reserved: its process died
//     holding the claim, or the Allocator's answer was lost, or handing a reservation back failed.
//     The store records each such match id in the same statement that returns its parties to the
//     queue. The pass asks GET /internal/matches/{match_id} and releases anything still live.
//   - An active match's end may never have arrived: the callback is the Allocator's outbox, which
//     retries, but nothing in this service would otherwise notice a match whose server is gone. The
//     pass asks about each active match in turn and ends one whose allocation has ended, telling its
//     parties exactly as the callback does.
//
// The spec's R20 adopts a reservation that landed. This service writes no match row before it
// reserves, so a landed reservation whose formation died has no row to adopt into, and by the time
// the claim has expired its parties are back in the queue and may already be in another match.
// Releasing it is the safe convergence: the parties are matched again on the next pass.
package repair

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// Store is what the pass reads and writes. *store.DB implements it.
type Store interface {
	DueReservationChecks(ctx context.Context, limit int) ([]store.ReservationCheck, error)
	DeferReservationCheck(ctx context.Context, matchID string, delay time.Duration) error
	ResolveReservationCheck(ctx context.Context, matchID string) error
	ActiveMatchesToCheck(ctx context.Context, minAge time.Duration, limit int) ([]store.ActiveMatch, error)
	MarkMatchChecked(ctx context.Context, matchID string) error
	EndPlaced(ctx context.Context, matchID, allocationID, reason string) ([]string, error)
}

// Allocator is the Allocator as the pass needs it. *allocation.Client implements it.
type Allocator interface {
	Match(ctx context.Context, matchID string) (allocation.Held, error)
	Release(ctx context.Context, allocationID string) error
}

// Returns tells a party its match ended. *session.Client implements it.
type Returns interface {
	MatchReturned(ctx context.Context, matchID, partyID, reason string) error
}

// reasonServerGone is the end reason given when the Allocator's answer names none.
const reasonServerGone = "server_dead"

// Worker runs the pass.
type Worker struct {
	Store     Store
	Allocator Allocator
	// Returns tells the parties of a match the pass ended. Nil ends the match and tells nobody;
	// each member then reads idle from the match route.
	Returns Returns
	// Interval is how often a pass runs (design/19 MM-6: 30 s).
	Interval time.Duration
	// MinAge is how long a match must have been active before the pass asks about it: younger,
	// and its end is still on its way as a callback.
	MinAge time.Duration
	// Batch bounds each half of one pass.
	Batch int
	// Exclusive, when set, runs a pass only while this copy holds a lock no other copy
	// holds (*store.DB's TryExclusive under store.RepairLockKey), reporting false when it
	// did not run it. With several copies of the Matchmaker every copy would otherwise run
	// the same pass over the same rows: the side effects are guarded, so the result is the
	// same, but every Allocator call and retry is made once per copy. Nil runs every pass,
	// which is what one copy needs.
	Exclusive func(ctx context.Context, fn func(context.Context)) (bool, error)
	Metrics   *metrics.Series
	Logger    *slog.Logger
}

// Run runs a pass every Interval until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	tick := time.NewTicker(w.interval())
	defer tick.Stop()
	for {
		w.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// pass runs one pass, under Exclusive when there is one. A copy that finds another holding
// the lock skips its turn; one that cannot take the lock at all (Postgres is unreachable)
// skips too, since every step of the pass needs Postgres anyway.
func (w *Worker) pass(ctx context.Context) {
	if w.Exclusive == nil {
		w.Once(ctx)
		return
	}
	ran, err := w.Exclusive(ctx, w.Once)
	switch {
	case err != nil && ctx.Err() == nil:
		w.logger().Error("cannot take the repair lock; skipping this pass", slog.Any("error", err))
	case !ran && err == nil:
		w.logger().Debug("another copy holds the repair lock; skipping this pass")
	}
}

// Once runs one pass: the reservation checks, then the active matches. It is what a test drives.
func (w *Worker) Once(ctx context.Context) {
	w.reservations(ctx)
	w.activeMatches(ctx)
}

// reservations settles each due reservation check.
func (w *Worker) reservations(ctx context.Context) {
	checks, err := w.Store.DueReservationChecks(ctx, w.batch())
	if err != nil {
		if ctx.Err() == nil {
			w.logger().Error("cannot list the reservation checks", slog.Any("error", err))
		}
		return
	}
	for _, check := range checks {
		if ctx.Err() != nil {
			return
		}
		w.settle(ctx, check)
	}
}

// settle asks about one formation that did not write its match and releases what it left held.
func (w *Worker) settle(ctx context.Context, check store.ReservationCheck) {
	log := w.logger().With(slog.String("match_id", check.MatchID))
	if check.Formed {
		// The match was written after all: its server is the one it plays on.
		w.resolve(ctx, check.MatchID, metrics.RepairFormed, log)
		return
	}

	held, err := w.Allocator.Match(ctx, check.MatchID)
	switch {
	case errors.Is(err, allocation.ErrNotHeld):
		w.resolve(ctx, check.MatchID, metrics.RepairNothingHeld, log)
		return
	case err != nil:
		w.retry(ctx, check, "cannot ask the allocator what a failed formation holds", err, log)
		return
	case !held.Live():
		w.resolve(ctx, check.MatchID, metrics.RepairNothingHeld, log)
		return
	}

	if err := w.Allocator.Release(ctx, held.AllocationID); err != nil {
		w.retry(ctx, check, "cannot release a failed formation's reservation", err, log.With(slog.String("allocation_id", held.AllocationID)))
		return
	}
	log.Info("released a server a failed formation had reserved", slog.String("allocation_id", held.AllocationID))
	w.resolve(ctx, check.MatchID, metrics.RepairReleased, log)
}

// resolve removes a settled check and counts it.
func (w *Worker) resolve(ctx context.Context, matchID, result string, log *slog.Logger) {
	if err := w.Store.ResolveReservationCheck(ctx, matchID); err != nil {
		if ctx.Err() == nil {
			log.Warn("a reservation check was settled and could not be removed; it is asked again", slog.Any("error", err))
		}
		return
	}
	w.Metrics.Repair(metrics.RepairReservation, result)
}

// retry puts a check off, longer each time it fails, and counts it.
func (w *Worker) retry(ctx context.Context, check store.ReservationCheck, msg string, cause error, log *slog.Logger) {
	if ctx.Err() != nil {
		return
	}
	w.Metrics.Repair(metrics.RepairReservation, metrics.RepairRetried)
	log.Warn(msg+"; it is asked again", slog.Int("attempts", check.Attempts+1), slog.Any("error", cause))
	if err := w.Store.DeferReservationCheck(ctx, check.MatchID, backoff(w.interval(), check.Attempts)); err != nil && ctx.Err() == nil {
		log.Warn("cannot defer a reservation check; it is asked on the next pass", slog.Any("error", err))
	}
}

// activeMatches asks about the least recently checked active matches and ends those whose server
// is gone.
func (w *Worker) activeMatches(ctx context.Context) {
	matches, err := w.Store.ActiveMatchesToCheck(ctx, w.minAge(), w.batch())
	if err != nil {
		if ctx.Err() == nil {
			w.logger().Error("cannot list the active matches to check", slog.Any("error", err))
		}
		return
	}
	for _, m := range matches {
		if ctx.Err() != nil {
			return
		}
		w.check(ctx, m)
	}
}

// check asks about one active match.
func (w *Worker) check(ctx context.Context, m store.ActiveMatch) {
	log := w.logger().With(slog.String("match_id", m.MatchID), slog.String("allocation_id", m.AllocationID))
	held, err := w.Allocator.Match(ctx, m.MatchID)
	switch {
	case errors.Is(err, allocation.ErrNotHeld):
		// An active match was written on an allocation the Allocator says it never held. That is
		// not a server that went away; it is two services that disagree (an Allocator pointed at
		// another database, or a URL pointed at another deployment), and ending every live match
		// on that answer would end matches people are playing. It is counted and logged for an
		// operator, and asked again on a later pass.
		w.Metrics.Repair(metrics.RepairMatchEnd, metrics.RepairUnknown)
		log.Error("the allocator says it never held an active match's allocation; the match is left as it is")
		w.mark(ctx, m.MatchID, log)
		return
	case err != nil:
		if ctx.Err() == nil {
			w.Metrics.Repair(metrics.RepairMatchEnd, metrics.RepairRetried)
			log.Warn("cannot ask the allocator about an active match; it is asked again", slog.Any("error", err))
		}
		return
	case held.AllocationID == m.AllocationID && held.Live():
		w.Metrics.Repair(metrics.RepairMatchEnd, metrics.RepairLive)
		w.mark(ctx, m.MatchID, log)
		return
	}

	// The match's own allocation is over: the Allocator answers the live one first, so an answer
	// that is not live, or that names another allocation, means this match's has ended.
	reason := reasonServerGone
	if held.AllocationID == m.AllocationID && held.EndReason != "" {
		reason = held.EndReason
	}
	parties, err := w.Store.EndPlaced(ctx, m.MatchID, m.AllocationID, reason)
	if err != nil {
		if ctx.Err() == nil {
			w.Metrics.Repair(metrics.RepairMatchEnd, metrics.RepairRetried)
			log.Error("cannot end a match whose server is gone; it is asked again", slog.Any("error", err))
		}
		return
	}
	if len(parties) == 0 {
		// The callback ended it between the read and this write, and has told the parties.
		return
	}
	w.Metrics.Repair(metrics.RepairMatchEnd, metrics.RepairEnded)
	w.Metrics.Match(m.PoolID, metrics.MatchEnded)
	log.Info("ended a match whose server is gone; its end callback never arrived",
		slog.String("reason", reason), slog.Int("parties", len(parties)))
	for _, partyID := range parties {
		if w.Returns == nil {
			break
		}
		err := w.Returns.MatchReturned(ctx, m.MatchID, partyID, reason)
		w.Metrics.Event(metrics.EventReturned, err)
		if err != nil && ctx.Err() == nil {
			log.Warn("could not tell a party its match ended; it reads idle from the match route",
				slog.String("party_id", partyID), slog.Any("error", err))
		}
	}
}

// mark records that a match was asked about, which sends it to the back of the line.
func (w *Worker) mark(ctx context.Context, matchID string, log *slog.Logger) {
	if err := w.Store.MarkMatchChecked(ctx, matchID); err != nil && ctx.Err() == nil {
		log.Warn("cannot record that a match was checked; it is checked again sooner", slog.Any("error", err))
	}
}

// backoff is how long a failed check waits: the interval, doubling per attempt, at most an hour.
func backoff(interval time.Duration, attempts int) time.Duration {
	d := interval
	for range min(attempts, 10) {
		d *= 2
		if d >= time.Hour {
			return time.Hour
		}
	}
	return d
}

func (w *Worker) interval() time.Duration {
	if w.Interval <= 0 {
		return 30 * time.Second
	}
	return w.Interval
}

func (w *Worker) minAge() time.Duration {
	if w.MinAge <= 0 {
		return time.Minute
	}
	return w.MinAge
}

func (w *Worker) batch() int {
	if w.Batch <= 0 {
		return 100
	}
	return w.Batch
}

func (w *Worker) logger() *slog.Logger {
	if w.Logger == nil {
		return slog.Default()
	}
	return w.Logger
}
