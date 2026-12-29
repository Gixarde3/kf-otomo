// Package formation turns queued parties into matches: it wakes when a lane is poked,
// claims the parties of one lane at a time, asks for a placement, and writes the match.
//
// It is a separate package from the store because it owns a decision the store should not
// make — when to look, and what to do when a step outside Postgres fails — while the store
// owns the two transactions that make a match a fact (the claim and the write). The
// Allocator is reached through one interface (Placement) and Session through another
// (Roster), so a step that fails outside Postgres fails in one place whichever step it is.
// Placement is wired: Placer reserves a server for the whole match through the Allocator's
// `POST /internal/matches` and releases it when the match is not written. Roster is wired too:
// SessionRoster reads each claimed party's members from Session's internal roster route, so a
// formed match records the players that were in it.
package formation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/regions"
	"github.com/otomo-live/otomo/services/matchmaker/internal/rules"
	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// The outcomes of one formation attempt. They are the label of
// matchmaker_formation_attempts_total and the "outcome" of the log line, so an operator
// sees the same words in both.
const (
	// OutcomeFormed: the parties were claimed and the match was written.
	OutcomeFormed = "formed"
	// OutcomeNotEnough: the lane holds fewer parties than the policy needs. Nothing was
	// claimed and nothing was written; the parties stay queued.
	OutcomeNotEnough = "not_enough"
	// OutcomeClaimLost: the claim expired between claiming the entries and writing the
	// match, and another formation took them. The match was rolled back.
	OutcomeClaimLost = "claim_lost"
	// OutcomePlacementFailed: no server was reserved — the Allocator had no capacity, refused
	// the request or could not be reached — so the parties were returned to the queue and
	// nothing was written.
	OutcomePlacementFailed = "placement_failed"
	// OutcomeError: anything else — Postgres, the roster, a malformed formation. The claim
	// is returned to the queue and the next attempt retries.
	OutcomeError = "error"
	// OutcomeTimedOut: no match could be filled and the lane's anchor had waited its pool's
	// max_wait, so it was failed with reason timeout and its members told (R15).
	OutcomeTimedOut = "timed_out"
	// OutcomeNoRules: no matchmaking.rules are loaded, or they name no pool for this lane, so
	// there is nothing to form against. The parties stay queued.
	OutcomeNoRules = "no_rules"
	// OutcomeLaneBusy: another copy of the Matchmaker was claiming in this lane at the
	// same moment (store.ErrLaneBusy). Nothing was claimed; that copy forms the lane, and
	// the next pass looks again.
	OutcomeLaneBusy = "lane_busy"
)

// reasonTimeout is the end_reason of a timed-out entry and the reason its members are told.
const reasonTimeout = "timeout"

// maxMatchesPerLane bounds one pass over a lane, so a burst of hundreds of parties is
// worked through in slices rather than in one call that holds the lane for a long time.
const maxMatchesPerLane = 32

// wakeBuffer holds the entry ids a burst of enqueues publishes. The subscriber drops a
// wake it cannot hand over rather than blocking the pubsub loop: the debounce sweep reads
// the lanes from Postgres, so a dropped wake costs one interval, never the work itself.
const wakeBuffer = 64

// Queue is the store calls formation makes. *store.DB implements it.
type Queue interface {
	// ClaimForMatch claims the lane's oldest parties for matchID, or answers
	// store.ErrNotEnoughEntries having claimed nothing.
	ClaimForMatch(ctx context.Context, lane store.Lane, policy store.Policy, matchID string, ttl time.Duration) (store.Claim, error)
	// ReleaseClaim returns a claim formation could not turn into a match.
	ReleaseClaim(ctx context.Context, matchID string) (int, error)
	// ReleaseClaimForCheck returns a claim and records its match for the repair pass to ask the
	// Allocator about, for an attempt that may have left a server reserved.
	ReleaseClaimForCheck(ctx context.Context, matchID string) (int, error)
	// WithdrawClaimed takes one claimed entry out of the queue for good: its party is gone.
	WithdrawClaimed(ctx context.Context, entryID, matchID string) error
	// ReleaseExpiredClaims returns every expired claim to the queue.
	ReleaseExpiredClaims(ctx context.Context) (int, error)
	// QueuedLanes lists the lanes that hold queued parties, oldest first.
	QueuedLanes(ctx context.Context, limit int) ([]store.Lane, error)
	// LaneOfEntry turns a wake message (an entry id) into its lane.
	LaneOfEntry(ctx context.Context, entryID string) (store.Lane, error)
	// FormMatch writes the match, its groups, its players and the entries it consumed.
	FormMatch(ctx context.Context, f store.Formation) error
	// FailExpiredAnchor fails the lane's anchor once it has waited maxWait (R15).
	FailExpiredAnchor(ctx context.Context, lane store.Lane, maxWait time.Duration) (store.Entry, bool, error)
}

// Timeouts tells a timed-out party's members that their queue ended (R15). It runs after
// the entry is failed, because an event follows the commit that made it true; a failure
// here is logged and leaves the entry failed. SessionTimeouts implements it.
type Timeouts interface {
	TimedOut(ctx context.Context, partyID string) error
}

// Found moves a written match's parties into it in Session (03-matchmaker §4 step 7). It runs
// after the match commits, because Session's state follows the queue rather than leading it
// (R23, R24); a failure here is logged and leaves the match written. SessionMatches
// implements it.
type Found interface {
	Matched(ctx context.Context, matchID string, parties []string, placement json.RawMessage) error
}

// Wakes is the queue index seen as a wake channel: one message per enqueue, carrying the
// entry id. *store.Index implements it.
type Wakes interface {
	WatchWakes(ctx context.Context, onWake func(entryID string) error) error
}

// Attempt is the record of one formation attempt for one lane.
type Attempt struct {
	Lane    store.Lane
	Outcome string
	// Reason is the error that produced a non-formed outcome, kept whole for the log line.
	Reason string
	// MatchID is set once the parties were claimed: it is the id the claim carries, whether
	// or not the match was written.
	MatchID string
	// Pool is the pool the match was filled in: the lane's own, or the one its anchor
	// expanded into (R16). Empty until parties are claimed.
	Pool string
	// Region is the region the match was formed for, when formation is region-aware.
	Region  string
	Parties int
	Players int
}

// Worker forms matches lane by lane.
type Worker struct {
	Queue     Queue
	Placement Placement
	// Roster names the players of a party. It is required: a worker without one fails every
	// attempt and returns its claim, because a match with no match_player rows is a match no
	// claim can be built from.
	Roster Roster
	// Rules is the matchmaking.rules in force (03-matchmaker §8.1): each lane's pool gives its
	// match_size, party_max_size, transport and waits. Nil, or a func that answers nil before
	// the first good document, forms nothing: no size is a constant of this service.
	Rules func() *rules.Rules
	// MaxWait, when positive, replaces every pool's max_wait (MATCHMAKER_QUEUE_MAX_WAIT), for
	// load tests that want timeouts sooner than a release would set them.
	MaxWait time.Duration
	// Timeouts tells a timed-out party's members. Nil fails the entry and tells nobody.
	Timeouts Timeouts
	// Found moves a written match's parties to matched in Session. Nil writes the match and
	// leaves Session's state alone.
	Found Found
	// Wakes is the lane wake channel. Nil means the worker only runs on its interval,
	// which is a degraded but correct mode.
	Wakes Wakes
	// Debounce is how often the periodic sweep looks for lanes nobody poked. It is the
	// worker's floor, not its latency: a wake runs sooner.
	Debounce time.Duration
	// WakeCoalesce is how long a burst of wakes is collected before the lanes they name are
	// formed, so a hundred enqueues in one lane are one pass rather than a hundred. It is
	// latency policy rather than game policy, so it is small and not configurable.
	WakeCoalesce time.Duration
	// ClaimTTL is how long a claim is held before an interrupted formation's parties
	// return to the queue.
	ClaimTTL time.Duration
	// LaneLimit bounds one periodic sweep.
	LaneLimit int
	Metrics   *Metrics
	// Series is the 03-matchmaker §10 series formation writes: waits, fill blocks, matches by
	// result, expired claims and the events it has Session send. Nil counts nothing.
	Series *metrics.Series
	Logger *slog.Logger
	// Regions makes formation region-aware (design/43): each attempt reads the policy in
	// force, and a region whose placement failed for want of capacity or reach is reported
	// back so it is left out for a while. Nil forms every match in the Allocator's own
	// region, as a single-region deployment always has.
	Regions RegionSource
}

// RegionSource is the region policy formation works under. *regions.Catalog implements it.
type RegionSource interface {
	// Policy is the region policy now: the default region and the regions with capacity.
	Policy() regions.Policy
	// Unplaceable reports that a placement in region failed: no capacity, the region's
	// Allocator could not be reached, or it refused.
	Unplaceable(region string)
}

// Run forms matches until ctx is cancelled.
//
// Two things start a pass: a wake from the lane channel, coalesced for Debounce so a burst
// of enqueues in one lane is one attempt rather than a hundred, and the interval itself,
// which sweeps every lane that holds a queued party. A wake can only shorten the wait; it
// can never be required, because a publish is not durable and the queue is.
func (w *Worker) Run(ctx context.Context) {
	wake := make(chan string, wakeBuffer)
	if w.Wakes != nil {
		go w.watchWakes(ctx, wake)
	}

	tick := time.NewTicker(w.debounce())
	defer tick.Stop()

	var (
		beat    *time.Timer // armed by the first wake of a burst
		beatC   <-chan time.Time
		pending = map[store.Lane]struct{}{}
		order   []store.Lane
	)

	for {
		select {
		case <-ctx.Done():
			if beat != nil {
				beat.Stop()
			}
			return

		case entryID := <-wake:
			lane, err := w.Queue.LaneOfEntry(ctx, entryID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					// The entry finished between the publish and this read — matched,
					// cancelled or ended — so there is no lane to form for it. Whatever else
					// is waiting in that lane is the sweep's work.
					continue
				}
				w.logger().Warn("cannot read the lane of a woken entry",
					slog.String("entry_id", entryID), slog.Any("error", err))
				continue
			}
			if _, seen := pending[lane]; !seen {
				pending[lane] = struct{}{}
				order = append(order, lane)
			}
			if beat == nil {
				beat = time.NewTimer(w.wakeCoalesce())
				beatC = beat.C
			}

		case <-beatC:
			beat.Stop()
			beat, beatC = nil, nil
			lanes := order
			clear(pending)
			order = nil
			w.pass(ctx, lanes)

		case <-tick.C:
			w.pass(ctx, nil)
		}
	}
}

// wakeResubscribe is the first wait before a broken wake subscription is opened again; it
// doubles up to a minute while the subscription keeps breaking. A variable so a test need not
// wait for it.
var wakeResubscribe = time.Second

// watchWakes subscribes to the lane wake channel until ctx is cancelled, handing each
// entry id to out. A subscription that breaks (Valkey restarted, or failed over to its
// replica through Sentinel: design/46 §5) is logged and opened again after a growing wait.
// The interval sweep is the whole of the worker's correctness and the wake only its latency,
// so formation carries on meanwhile; but a subscription given up for good would leave every
// match waiting for the sweep until the next restart.
func (w *Worker) watchWakes(ctx context.Context, out chan<- string) {
	delay := wakeResubscribe
	for {
		started := time.Now()
		err := w.Wakes.WatchWakes(ctx, func(entryID string) error {
			if entryID == "" {
				return nil
			}
			select {
			case out <- entryID:
			default:
			}
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			delay = wakeResubscribe
		}
		w.logger().Error("the lane wake subscription stopped; formation continues on its interval until it is back",
			slog.Any("error", err), slog.Duration("resubscribe_in", delay))
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, time.Minute)
	}
}

// Once runs one full pass — expired claims, then every lane that holds a queued party —
// and returns what each attempt did. It is what a test drives instead of Run.
func (w *Worker) Once(ctx context.Context) []Attempt {
	return w.pass(ctx, nil)
}

// pass is one round of work: return expired claims, then attempt each lane in turn. lanes
// nil means every queued lane (the periodic sweep); a list means only those (a wake).
//
// Lanes are attempted one at a time and in order, so two matches in one lane are FIFO and
// a slow placement for one lane does not delay another by more than one attempt.
func (w *Worker) pass(ctx context.Context, lanes []store.Lane) []Attempt {
	if released, err := w.Queue.ReleaseExpiredClaims(ctx); err != nil {
		if ctx.Err() == nil {
			w.logger().Error("cannot return expired claims to the queue", slog.Any("error", err))
		}
	} else if released > 0 {
		w.Series.ClaimsExpired(released)
		w.logger().Info("expired formation claims returned to the queue; the repair pass asks what they left reserved",
			slog.Int("entries", released))
	}

	if lanes == nil {
		var err error
		lanes, err = w.Queue.QueuedLanes(ctx, w.laneLimit())
		if err != nil {
			if ctx.Err() == nil {
				w.logger().Error("cannot list the queued lanes", slog.Any("error", err))
			}
			return nil
		}
	}

	var attempts []Attempt
	for _, lane := range lanes {
		if ctx.Err() != nil {
			return attempts
		}
		attempts = append(attempts, w.formLane(ctx, lane)...)
	}
	return attempts
}

// formLane forms as many matches as one lane can supply, up to maxMatchesPerLane, and
// stops at the first attempt that did not form one: the reason it stopped is also the
// reason the next attempt would.
func (w *Worker) formLane(ctx context.Context, lane store.Lane) []Attempt {
	var attempts []Attempt
	for range maxMatchesPerLane {
		if ctx.Err() != nil {
			return attempts
		}
		at := w.Attempt(ctx, lane)
		attempts = append(attempts, at)
		if at.Outcome != OutcomeFormed {
			return attempts
		}
	}
	return attempts
}

// Attempt forms at most one match in one lane.
//
// The order is the one design/19 §3 gives: claim the parties, ask for a placement, then
// write the match and move the entries to matched in one transaction. The claim is what
// makes the middle step safe to fail — a placement that refuses, a roster that cannot be
// read, a crash: the entries return to the queue, immediately if this process is alive to
// release them and when the claim expires if it is not. A reservation that was made is
// released on the same path, so a failure after the Allocator said yes does not hold a
// server nothing is going to play on.
func (w *Worker) Attempt(ctx context.Context, lane store.Lane) (at Attempt) {
	at = Attempt{Lane: lane, Outcome: OutcomeError}

	r := w.rules()
	pool, ok := r.lookup(lane.PoolID)
	if !ok {
		// No rules yet, or a pool taken out of them: its parties cannot be matched, and its
		// max_wait went with it. A cancel still works, and a release that names the pool again
		// picks them up where they were.
		at.Outcome = OutcomeNoRules
		at.Reason = fmt.Sprintf("no matchmaking.rules pool %q is loaded", lane.PoolID)
		w.record(at)
		return at
	}

	matchID := uuid.New().String()
	policy := r.policy(pool, lane.SettingsKey)
	if w.Regions != nil {
		policy.Regions = w.Regions.Policy()
	}
	claim, err := w.Queue.ClaimForMatch(ctx, lane, policy, matchID, w.claimTTL())
	if err != nil {
		if errors.Is(err, store.ErrNotEnoughEntries) {
			at.Outcome = OutcomeNotEnough
			at.Reason = err.Error()
			w.Series.FillBlocked(lane.PoolID)
			w.timeOut(ctx, &at, pool)
			w.record(at)
			return at
		}
		if errors.Is(err, store.ErrLaneBusy) {
			// Not "not enough": the lane's anchor must not be timed out, nor the lane
			// counted as blocked, because another copy is forming it right now.
			at.Outcome = OutcomeLaneBusy
			at.Reason = err.Error()
			w.record(at)
			return at
		}
		at.Reason = err.Error()
		w.record(at)
		return at
	}
	at.MatchID, at.Parties, at.Players = matchID, len(claim.Entries), claim.Players()
	at.Pool, at.Region = claim.Lane.PoolID, claim.Region
	// The match is the pool it was filled in: the lane's own, or the one it expanded into. Its
	// transport is that pool's.
	matchPool, _ := r.lookup(claim.Lane.PoolID)

	formed := false
	// placed is the reservation once one is made, and empty before that. Everything below can
	// fail after it is set — the match write is the obvious one, a lost claim included — and a
	// hold that outlives its failed formation is a server nothing can use until the reservation
	// expires.
	var placed store.Placement
	// asked is set once the Allocator has been asked for a server, and reserveErr is what that
	// answered. Together they say whether a failed attempt can be sure it holds nothing.
	var (
		asked      bool
		reserveErr error
	)
	defer func() {
		if formed {
			return
		}
		if asked {
			w.Series.Match(at.Pool, metrics.MatchAbandoned)
		}
		// The parties first: they are a local update and the lane's next attempt can start on
		// them, while the release is a network call to the Allocator.
		//
		// An attempt that holds a reservation, or whose request may have landed without an answer
		// it could read, also records the match for the repair pass (03-matchmaker §9): the
		// release below is best-effort, and a reservation it could not hand back would otherwise
		// hold a server until the Allocator expires it. An attempt that never reached the
		// Allocator, or was answered plainly that nothing was reserved, has nothing to check.
		release := w.Queue.ReleaseClaim
		if placed.AllocationID != "" || errors.Is(reserveErr, allocation.ErrUnavailable) {
			release = w.Queue.ReleaseClaimForCheck
		}
		if _, err := release(ctx, matchID); err != nil && ctx.Err() == nil {
			w.logger().Warn("cannot return a claim to the queue; its parties come back when it expires",
				slog.String("match_id", matchID), slog.Any("error", err))
		}
		if placed.AllocationID != "" {
			// WithoutCancel: a worker that is shutting down still has to hand the server back,
			// and the client's own timeout bounds how long that can take.
			w.placement().Release(context.WithoutCancel(ctx), placed.AllocationID)
		}
	}()

	groups, parties, err := w.readRosters(ctx, matchID, claim.Entries)
	if err != nil {
		at.Reason = err.Error()
		w.record(at)
		return at
	}
	// The players that will be written, not the sizes the entries claimed: they are the same
	// number when the invariant holds, and this is the one the attempt reports and the match
	// records.
	at.Players = 0
	for _, g := range groups {
		at.Players += len(g.PlayerIDs)
	}

	asked = true
	placement, err := w.placement().Reserve(ctx, ReserveRequest{
		MatchID: matchID, Lane: claim.Lane, Transport: matchPool.Transport, Parties: parties, Region: claim.Region,
	})
	if err != nil {
		reserveErr = err
		if w.Regions != nil && claim.Region != "" {
			// No capacity, unreachable, or refused (a region the relay does not reach, or an
			// Allocator that does not serve it): its parties widen elsewhere for a while.
			w.Regions.Unplaceable(claim.Region)
		}
		at.Outcome = OutcomePlacementFailed
		at.Reason = err.Error()
		w.record(at)
		return at
	}
	// From here the reservation exists, and every return below releases it through the deferred
	// function above unless the match is written.
	placed = placement

	if err := w.Queue.FormMatch(ctx, store.Formation{
		MatchID:   matchID,
		Lane:      claim.Lane,
		Groups:    groups,
		Placement: placement,
	}); err != nil {
		if errors.Is(err, store.ErrClaimLost) {
			at.Outcome = OutcomeClaimLost
		}
		at.Reason = err.Error()
		w.record(at)
		return at
	}

	formed = true
	at.Outcome = OutcomeFormed
	w.Series.Match(at.Pool, metrics.MatchFormed)
	for _, e := range claim.Entries {
		// Each party's wait is counted in the pool it waited in, which for an expanded match is
		// not always the pool it was matched in (R16).
		w.Series.QueueWait(e.PoolID, metrics.WaitMatched, time.Since(e.EnqueuedAt))
	}
	if w.Found != nil {
		parties := make([]string, len(groups))
		for i, g := range groups {
			parties[i] = g.PartyID
		}
		err := w.Found.Matched(ctx, matchID, parties, placement.Descriptor)
		w.Series.Event(metrics.EventFound, err)
		if err != nil && ctx.Err() == nil {
			w.logger().Warn("a formed match's parties were not all moved to matched in Session; the match stands",
				slog.String("match_id", matchID), slog.Any("error", err))
		}
	}
	w.record(at)
	return at
}

// readRosters reads every claimed party's roster and returns the match's groups and the parties
// to place, in claim order.
//
// The reads run concurrently: a match of several parties against a slow Session would otherwise
// cost one timeout per party while the claim aged. Each party's players keep the order Session
// names them in, and the union is de-duplicated in that order — a player an earlier party
// already named is not named again. Both are what makes the written list stable: the same
// parties and the same Session answer produce the same match_player rows whatever order the
// reads finish in.
//
// The counts are the invariant that makes the list trustworthy, and they fail the attempt rather
// than being adjusted: a party whose roster names a different number of distinct players than the
// queue entry's party_size, and a union shorter than the sum of those sizes (which is what one
// player in two parties of a match produces), are both refused. Padding to the size would put a
// player in a match they were not in; trimming would drop one who was. The deferred release in
// Attempt returns the claim, and no match and no reservation are written.
func (w *Worker) readRosters(ctx context.Context, matchID string, entries []store.Entry) ([]store.MatchGroup, []Party, error) {
	if w.Roster == nil {
		return nil, nil, errors.New("read the rosters: formation has no roster source, so a match could not name its players")
	}

	var (
		wg      sync.WaitGroup
		rosters = make([][]string, len(entries))
		leaders = make([]string, len(entries))
		errs    = make([]error, len(entries))
	)
	withLeaders, _ := w.Roster.(LeaderRoster)
	for i, entry := range entries {
		wg.Add(1)
		go func(i int, entry store.Entry) {
			defer wg.Done()
			var (
				players []string
				err     error
			)
			if withLeaders != nil {
				players, leaders[i], err = withLeaders.PlayersAndLeader(ctx, entry.PartyID)
			} else {
				players, err = w.Roster.Players(ctx, entry.PartyID)
			}
			if err != nil {
				errs[i] = fmt.Errorf("read the roster of party %s: %w", entry.PartyID, err)
				return
			}
			rosters[i] = players
		}(i, entry)
	}
	wg.Wait()
	// A party Session answers it has no record of was dissolved while it queued: a staff
	// force-disband deletes a party in any state and does not withdraw its entry (#199). No later
	// pass can match it, and as its lane's oldest entry it would be claimed and refused on every
	// pass, keeping the lane from forming at all. It is withdrawn here, and the attempt fails so
	// the other parties go back to wait for the next pass.
	for i, err := range errs {
		if !errors.Is(err, session.ErrPartyNotFound) {
			continue
		}
		entry := entries[i]
		if werr := w.Queue.WithdrawClaimed(ctx, entry.EntryID, matchID); werr != nil {
			if ctx.Err() == nil {
				w.logger().Warn("cannot withdraw the entry of a party Session no longer has; the next pass tries again",
					slog.String("entry_id", entry.EntryID), slog.String("party_id", entry.PartyID), slog.Any("error", werr))
			}
			continue
		}
		w.logger().Info("withdrew the queue entry of a party Session no longer has",
			slog.String("entry_id", entry.EntryID), slog.String("party_id", entry.PartyID), slog.String("pool_id", entry.PoolID))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, nil, err
	}

	groups := make([]store.MatchGroup, 0, len(entries))
	parties := make([]Party, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	total, want := 0, 0
	for i, entry := range entries {
		players := make([]string, 0, len(rosters[i]))
		for _, playerID := range rosters[i] {
			if _, dup := seen[playerID]; dup {
				continue
			}
			seen[playerID] = struct{}{}
			players = append(players, playerID)
		}
		if len(players) != entry.PartySize {
			return nil, nil, fmt.Errorf("%w: party %s queued %d players and its roster names %d distinct of %d",
				ErrRosterMismatch, entry.PartyID, entry.PartySize, len(players), len(rosters[i]))
		}
		total += len(players)
		want += entry.PartySize
		groups = append(groups, store.MatchGroup{
			PartyID:   entry.PartyID,
			EntryID:   entry.EntryID,
			PartySize: entry.PartySize,
			PlayerIDs: players,
		})
		parties = append(parties, Party{PartyID: entry.PartyID, PartySize: entry.PartySize, PlayerIDs: players, LeaderID: leaders[i]})
	}
	if total != want {
		return nil, nil, fmt.Errorf("%w: the claimed parties hold %d players and their rosters name %d",
			ErrRosterMismatch, want, total)
	}
	return groups, parties, nil
}

// record counts and logs one attempt. The level is the part an operator reads: a formed
// match and a returned claim are worth seeing at info, a lane that is merely short of
// parties is not (it is the normal state of a thin queue, and it repeats every interval),
// and anything that kept waiting players in the queue is a warning or an error.
func (w *Worker) record(at Attempt) {
	w.metrics().Observe(at.Outcome)
	log := w.logger().With(
		slog.String("pool_id", at.Lane.PoolID),
		slog.String("settings_key", at.Lane.SettingsKey),
		slog.String("outcome", at.Outcome),
	)
	switch at.Outcome {
	case OutcomeFormed:
		log.Info("match formed",
			slog.String("match_id", at.MatchID),
			slog.String("match_pool", at.Pool),
			slog.String("region", at.Region),
			slog.Int("parties", at.Parties),
			slog.Int("players", at.Players))
	case OutcomeNotEnough, OutcomeNoRules:
		log.Debug("lane is short of parties", slog.String("reason", at.Reason))
	case OutcomeLaneBusy:
		log.Debug("another copy is forming the lane", slog.String("reason", at.Reason))
	case OutcomeTimedOut:
		log.Info("a party waited its pool's max_wait and its queue ended", slog.String("reason", at.Reason))
	case OutcomeClaimLost:
		log.Warn("claim lost before the match was written", slog.String("match_id", at.MatchID), slog.String("reason", at.Reason))
	case OutcomePlacementFailed:
		log.Warn("no placement; the parties stay queued",
			slog.String("match_id", at.MatchID), slog.Int("parties", at.Parties), slog.String("reason", at.Reason))
	default:
		log.Error("formation attempt failed",
			slog.String("match_id", at.MatchID), slog.String("reason", at.Reason))
	}
}

func (w *Worker) wakeCoalesce() time.Duration {
	if w.WakeCoalesce <= 0 {
		return 25 * time.Millisecond
	}
	return w.WakeCoalesce
}

func (w *Worker) debounce() time.Duration {
	if w.Debounce <= 0 {
		return time.Second
	}
	return w.Debounce
}

func (w *Worker) claimTTL() time.Duration {
	if w.ClaimTTL <= 0 {
		return 30 * time.Second
	}
	return w.ClaimTTL
}

func (w *Worker) laneLimit() int {
	if w.LaneLimit <= 0 {
		return 64
	}
	return w.LaneLimit
}

func (w *Worker) logger() *slog.Logger {
	if w.Logger == nil {
		return slog.Default()
	}
	return w.Logger
}

// metrics may be nil: (*Metrics).Observe is safe on a nil receiver, so a Worker without a
// registry still forms matches and simply counts nothing.
func (w *Worker) metrics() *Metrics { return w.Metrics }

func (w *Worker) placement() Placement {
	if w.Placement == nil {
		return Unplaced{}
	}
	return w.Placement
}
