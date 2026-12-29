package formation

import (
	"context"
	"log/slog"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/rules"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// loaded is the rules in force for one attempt, read once so a release that lands mid-attempt
// cannot give the claim one pool and the placement another. Its zero value has no pools.
type loaded struct{ r *rules.Rules }

func (w *Worker) rules() loaded {
	if w.Rules == nil {
		return loaded{}
	}
	return loaded{r: w.Rules()}
}

// lookup returns the pool a lane names, and false when no rules are loaded or they do not
// name it.
func (l loaded) lookup(poolID string) (rules.Pool, bool) {
	if l.r == nil {
		return rules.Pool{}, false
	}
	p, ok := l.r.Pools[poolID]
	return p, ok
}

// policy turns a pool into the store's Policy for one lane. A target of expand_to is kept
// only when it is loaded and its lobby accepts the lane's settings: settings are a filter,
// not a hint, in the pool expanded into as in the lane's own (R8, R16).
func (l loaded) policy(pool rules.Pool, settingsKey string) store.Policy {
	p := store.Policy{
		MatchSize:    pool.MatchSize,
		PartyMaxSize: pool.PartyMaxSize,
		ExpandAfter:  pool.ExpandAfter(),
	}
	for _, id := range pool.Queue.ExpandTo {
		target, ok := l.lookup(id)
		if !ok || !target.Accepts(settingsKey) {
			continue
		}
		p.ExpandTo = append(p.ExpandTo, store.Target{
			PoolID: id, MatchSize: target.MatchSize, PartyMaxSize: target.PartyMaxSize,
		})
	}
	return p
}

// timeOut is R15 for a lane that could not fill a match: the anchor, once it has waited the
// pool's max_wait (or MaxWait, when set), is failed with reason timeout, and then its members
// are told. At most one entry per attempt. It changes the attempt's outcome only when an
// entry was failed.
func (w *Worker) timeOut(ctx context.Context, at *Attempt, pool rules.Pool) {
	maxWait := pool.MaxWait()
	if w.MaxWait > 0 {
		maxWait = w.MaxWait
	}
	if maxWait <= 0 {
		return
	}
	entry, failed, err := w.Queue.FailExpiredAnchor(ctx, at.Lane, maxWait)
	if err != nil {
		if ctx.Err() == nil {
			w.logger().Error("cannot fail a timed-out queue entry; the next attempt tries again",
				slog.String("pool_id", at.Lane.PoolID), slog.Any("error", err))
		}
		return
	}
	if !failed {
		return
	}
	at.Outcome = OutcomeTimedOut
	at.Reason = "the anchor waited " + maxWait.String() + " without a match"
	at.Parties, at.Players = 1, entry.PartySize
	w.Series.Match(entry.PoolID, metrics.MatchTimeout)
	w.Series.QueueWait(entry.PoolID, metrics.WaitTimeout, time.Since(entry.EnqueuedAt))
	if w.Timeouts == nil {
		return
	}
	err = w.Timeouts.TimedOut(ctx, entry.PartyID)
	w.Series.Event(metrics.EventFailed, err)
	if err != nil && ctx.Err() == nil {
		w.logger().Warn("a timed-out party's members were not told; the entry stays failed",
			slog.String("entry_id", entry.EntryID), slog.Any("error", err))
	}
}
