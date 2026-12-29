package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Progress and claims: the generic form of a mission, a quest, a battle-pass row or an
// achievement.
//
// A counter is what a game server reports against ("a battle was won", "five kilometres were
// flown"); a track is a ladder of targets on that counter with a reward class at each rung; a
// term decides when progress starts again. The service knows none of those words — it knows
// counters, tracks, periods and classes — so a second game describes its own ladders as data.
//
// The period is computed from the term and the clock (rules.Term.Period), which is why a daily
// reset needs no job: a new day is a new period, and a period with no rows is a counter at zero.
// A lifetime term's period is the constant "all", so there is nothing to reset and a lifetime
// ladder's row accumulates for as long as the player exists.
//
// A counter is either cumulative — each report adds a delta — or a gauge, where each report sets
// the present value and the row keeps a high-water mark beside it (progress_counter.best). A gauge
// is what a streak is: the value falls to zero on a loss, the mark does not, and a step's target is
// compared against the mark (rules.Track.Measured). The two modes have two routes and neither
// accepts the other's body.

// ReportProgress advances a cumulative counter for a player. It is the one internal route a game
// server calls at the end of a battle for a counter that counts up, and it is keyed: a retried
// report advances the counter once.
//
// One report may move several counters' worth of tracks — a daily and a lifetime ladder on the
// same counter is the ordinary case — so the answer names every track that moved.
func (l *Ledger) ReportProgress(ctx context.Context, req ledger.ProgressRequest) (ledger.ProgressResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.ProgressResult{}, err
	}
	set := l.cur()
	if !set.KnowsCounter(req.Counter) {
		return ledger.ProgressResult{}, fmt.Errorf("%w: %q (configured counters: %v)",
			ledger.ErrUnknownCounter, req.Counter, set.Counters())
	}
	if mode := set.CounterMode(req.Counter); mode != rules.ModeCumulative {
		// A gauge is set, never added to. Adding a delta to a streak would count wins rather than
		// consecutive wins, and the difference is exactly what the ladder is for, so this is a
		// refusal with a name rather than a silent `value += delta`.
		return ledger.ProgressResult{}, fmt.Errorf("%w: counter %q is %s; POST /internal/economy/progress/gauge sets it",
			ledger.ErrCounterMode, req.Counter, mode)
	}
	// A counter is sugar: it is the fact counter.<name>.advanced with the delta as its `value`.
	// Every existing track is a fact track measuring sum(value), which is why no published document
	// has to change and no existing report changes meaning.
	fact := rules.CounterFact(req.Counter)
	values, err := set.ValidateFact(fact, map[string]json.RawMessage{
		"value": json.RawMessage(strconv.FormatInt(req.Delta, 10)),
	})
	if err != nil {
		return ledger.ProgressResult{}, fmt.Errorf("%w: %v", ledger.ErrInvalidRequest, err)
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.ProgressResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpProgress)
	if err != nil {
		return ledger.ProgressResult{}, err
	}
	if replay {
		var res ledger.ProgressResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.ProgressResult{}, err
		}
		res.Replayed = true
		return res, nil
	}

	tracks, err := l.applyFact(ctx, tx, set, req.PlayerID, fact, values, l.now())
	if err != nil {
		return ledger.ProgressResult{}, err
	}
	claims, entries, err := l.autoClaim(ctx, tx, set, req.PlayerID, req.Key, set.TracksForFact(fact))
	if err != nil {
		return ledger.ProgressResult{}, err
	}
	res := ledger.ProgressResult{PlayerID: req.PlayerID, Counter: req.Counter, Key: req.Key, Tracks: tracks, AutoClaims: claims}

	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.ProgressResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.ProgressResult{}, fmt.Errorf("commit: %w", err)
	}
	l.recordAutoClaims(claims, entries)
	return res, nil
}

// SetGauge reports the present value of a gauge counter: a current run length is 5 while it runs and 0 the
// moment it ends, and the caller sends the number rather than a delta. Every period the counter's
// tracks live in gets the value; each keeps its own high-water mark, so "peak streak today" and
// "peak streak ever" are both answered without a second mechanism.
//
// The write is keyed like every other internal call, and a replay does not write. It does not answer
// the stored result either: a set is not an increment, so "the value after the original call" is a
// stale answer to "where is this streak now" — a replayed set of 3 landing after the counter reached
// 7 would tell a client to stop showing a rung that is really earned. A replay re-reads and answers
// the counter as it stands, flagged replayed.
func (l *Ledger) SetGauge(ctx context.Context, req ledger.GaugeRequest) (ledger.GaugeResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.GaugeResult{}, err
	}
	set := l.cur()
	if !set.KnowsCounter(req.Counter) {
		return ledger.GaugeResult{}, fmt.Errorf("%w: %q (configured counters: %v)",
			ledger.ErrUnknownCounter, req.Counter, set.Counters())
	}
	if mode := set.CounterMode(req.Counter); mode != rules.ModeGauge {
		// Setting a cumulative counter would discard everything before this report — a lifetime
		// total is not a state a caller can restate — so it is refused by name, the mirror of the
		// refusal ReportProgress gives a gauge.
		return ledger.GaugeResult{}, fmt.Errorf("%w: counter %q is %s; POST /internal/economy/progress adds to it",
			ledger.ErrCounterMode, req.Counter, mode)
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.GaugeResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpGauge)
	if err != nil {
		return ledger.GaugeResult{}, err
	}
	if replay {
		tracks, err := l.gaugeState(ctx, tx, req.PlayerID, req.Counter)
		if err != nil {
			return ledger.GaugeResult{}, err
		}
		return ledger.GaugeResult{
			PlayerID: req.PlayerID, Counter: req.Counter, Key: req.Key,
			Tracks: tracks, Replayed: true,
		}, nil
	}

	// One row per period, written once: two tracks on the same term share the row, exactly as two
	// cumulative tracks do, so one set cannot lift one period's mark twice.
	written := map[string]bool{}
	for _, track := range set.TracksFor(req.Counter) {
		period := track.Term.Period(l.now())
		if period == "" || written[period] {
			continue
		}
		if _, _, err := setGauge(ctx, tx, req.PlayerID, req.Counter, period, req.Value); err != nil {
			return ledger.GaugeResult{}, err
		}
		written[period] = true
	}
	tracks, err := l.gaugeState(ctx, tx, req.PlayerID, req.Counter)
	if err != nil {
		return ledger.GaugeResult{}, err
	}
	claims, entries, err := l.autoClaim(ctx, tx, set, req.PlayerID, req.Key, set.TracksFor(req.Counter))
	if err != nil {
		return ledger.GaugeResult{}, err
	}
	res := ledger.GaugeResult{PlayerID: req.PlayerID, Counter: req.Counter, Key: req.Key, Tracks: tracks, AutoClaims: claims}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.GaugeResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.GaugeResult{}, fmt.Errorf("commit: %w", err)
	}
	l.recordAutoClaims(claims, entries)
	return res, nil
}

// gaugeState reads every track on one gauge counter as it stands now, for the answer a set gives.
func (l *Ledger) gaugeState(ctx context.Context, q rowQuerier, playerID uuid.UUID, counter string) ([]ledger.TrackProgress, error) {
	tracks := l.cur().TracksFor(counter)
	out := make([]ledger.TrackProgress, 0, len(tracks))
	for _, track := range tracks {
		period := track.Term.Period(l.now())
		if period == "" {
			continue
		}
		value, best, err := counterState(ctx, q, playerID, counter, period)
		if err != nil {
			return nil, err
		}
		out = append(out, ledger.TrackProgress{TrackID: track.ID, Period: period, Value: value, Best: best})
	}
	return out, nil
}

// addProgress moves one cumulative counter row and returns its new value and high-water mark. The
// upsert is the write and the lock at once, so two reports for one player and period serialise here.
//
// The mark is maintained for every row, not only gauge ones: a cumulative counter only ever rises, so
// its mark is its value, and keeping the two in step means a counter that is later re-declared as a
// gauge starts from an honest peak instead of from zero.
func addProgress(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, counter, period string, delta int64) (int64, int64, error) {
	var value, best int64
	err := tx.QueryRow(ctx, `
		INSERT INTO progress_counter (player_id, counter, period, value, best)
		VALUES ($1::uuid, $2, $3, $4, $4)
		ON CONFLICT (player_id, counter, period)
		DO UPDATE SET value = progress_counter.value + EXCLUDED.value,
		              best  = GREATEST(progress_counter.best, progress_counter.value + EXCLUDED.value),
		              updated_at = now()
		RETURNING value, best`, playerID.String(), counter, period, delta).Scan(&value, &best)
	if err != nil {
		return 0, 0, fmt.Errorf("record progress: %w", err)
	}
	return value, best, nil
}

// setGauge sets one gauge counter row and returns its value and high-water mark. The upsert is the
// lock, so a set and a set racing on one row serialise and the later one wins.
//
// The mark is `GREATEST(old mark, new value)`, which is what makes two properties fall out of one
// statement: the mark never falls, so a rung reached at a peak stays reached; and re-sending a value
// the counter has already had changes nothing, so a replay that slips past the idempotency row (a
// different key, the same number) cannot move the mark either.
func setGauge(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, counter, period string, value int64) (int64, int64, error) {
	var current, best int64
	err := tx.QueryRow(ctx, `
		INSERT INTO progress_counter (player_id, counter, period, value, best)
		VALUES ($1::uuid, $2, $3, $4, $4)
		ON CONFLICT (player_id, counter, period)
		DO UPDATE SET value = EXCLUDED.value,
		              best  = GREATEST(progress_counter.best, EXCLUDED.value),
		              updated_at = now()
		RETURNING value, best`, playerID.String(), counter, period, value).Scan(&current, &best)
	if err != nil {
		return 0, 0, fmt.Errorf("set gauge: %w", err)
	}
	return current, best, nil
}

// counterState reads one counter for one period: its value and its high-water mark, both zero when
// the player has no row. The two are read together because every caller needs to decide which one a
// step is measured against (rules.Track.Measured), and two queries could answer from two moments.
func counterState(ctx context.Context, q rowQuerier, playerID uuid.UUID, counter, period string) (int64, int64, error) {
	var value, best int64
	err := q.QueryRow(ctx, `
		SELECT value, best FROM progress_counter
		WHERE player_id = $1::uuid AND counter = $2 AND period = $3`,
		playerID.String(), counter, period).Scan(&value, &best)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("read progress: %w", err)
	}
	return value, best, nil
}

// counterValue reads one counter's value for one period, zero when there is no row. It is the
// value-only read a fact track's own accumulator has, so both kinds of track answer through one
// call in trackValue and applyFact.
func counterValue(ctx context.Context, q rowQuerier, playerID uuid.UUID, counter, period string) (int64, error) {
	value, _, err := counterState(ctx, q, playerID, counter, period)
	return value, err
}

// trackStateValues reads a track's accumulator for one period and the high-water mark its steps are
// measured against. A counter track (the legacy trigger, gauge or cumulative) reads both from its
// shared progress_counter row, where the mark is per period — a daily streak's peak is today's. A
// fact track accumulates its own progress_fact row and its mark is the best value it has ever held
// in any period.
func trackStateValues(ctx context.Context, q rowQuerier, playerID uuid.UUID, track rules.Track, period string) (int64, int64, error) {
	if track.Counter != "" {
		return counterState(ctx, q, playerID, track.Counter, period)
	}
	if track.Streaks() {
		// A streak's mark is its own period's, like a gauge's: the run falls, the peak does not.
		return factState(ctx, q, playerID, track.ID, period)
	}
	value, err := trackValue(ctx, q, playerID, track, period)
	if err != nil {
		return 0, 0, err
	}
	best, err := bestValue(ctx, q, playerID, track)
	if err != nil {
		return 0, 0, err
	}
	return value, best, nil
}

// claimed is one claimed rung, as the claim arithmetic needs it.
type claimed struct {
	repetition int
	step       int
}

// claimsFor lists what a player has already claimed on a track in a period, in claim order (the
// order is what makes "the next rung" a count rather than a search).
func claimsFor(ctx context.Context, q rowsQuerier, playerID uuid.UUID, trackID, period string) ([]claimed, error) {
	rows, err := q.Query(ctx, `
		SELECT repetition, step_index FROM progress_claim
		WHERE player_id = $1::uuid AND track_id = $2 AND period = $3
		ORDER BY repetition, step_index`, playerID.String(), trackID, period)
	if err != nil {
		return nil, fmt.Errorf("read claims: %w", err)
	}
	defer rows.Close()
	out := make([]claimed, 0, 8)
	for rows.Next() {
		var c claimed
		if err := rows.Scan(&c.repetition, &c.step); err != nil {
			return nil, fmt.Errorf("scan claim: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// nextRung is where a track stands: the rung a claim would take, whether the counter has reached
// it, and which repetition it belongs to.
//
// The arithmetic is one line of arithmetic and one decision:
//
//   - a non-repeating track walks its steps once, so the rung after the highest one claimed is the next;
//   - a repeating track restarts at its first step after the last one, and each repetition costs
//     the ladder's *final* target in counter value. That is what makes progress the bound on a
//     repeat: the second pass through a ladder whose last target is 10 needs 20 units, not 10,
//     so a repeating ladder cannot be claimed faster than it is earned.
func nextRung(track rules.Track, claims []claimed, value int64) (repetition, step int, target int64, claimable bool) {
	if len(track.Steps) == 0 {
		return 0, 0, 0, false
	}
	// The rung a claim would take is the one after the highest already claimed, not the one after
	// the *count* of claims. Those are the same number until a release republishes a ladder with a
	// different number of steps, and then the count lands on a rung an old claim already holds —
	// which made a repeating ladder answer "already claimed" for ever.
	last := lastTarget(track)
	repetition, step = 0, 0
	if n := len(claims); n > 0 {
		high := claims[0]
		for _, c := range claims[1:] {
			if c.repetition > high.repetition || (c.repetition == high.repetition && c.step > high.step) {
				high = c
			}
		}
		if !track.Repeat && (high.repetition > 0 || high.step >= len(track.Steps)-1) {
			// A ladder that was repeating when these claims were made and is not repeating now has
			// run out: republishing it must not keep paying rungs past its last step.
			return 0, 0, 0, false
		}
		repetition, step = high.repetition, high.step+1
		if step >= len(track.Steps) {
			repetition, step = repetition+1, 0
		}
	}
	target = track.Steps[step].Target + int64(repetition)*last
	return repetition, step, target, value >= target
}

// Tasks reports every track a player has, with its progress in the current period and which rung
// is claimable. It is the player route's whole payload: one call, one period, no per-track call.
func (l *Ledger) Tasks(ctx context.Context, playerID uuid.UUID) ([]ledger.TrackState, error) {
	now := l.now()
	set := l.cur()
	// Each track as this player sees it: a track that is a variant point shows the player's
	// variant's rewards (design/37 §10.3).
	tracks := set.PlayerTracks(l.viewer(ctx, playerID, now))
	out := make([]ledger.TrackState, 0, len(tracks))
	for _, track := range tracks {
		period := track.Term.Period(now)
		if period == "" {
			// Closed: report it with no period so a client can hide it rather than show an
			// unreachable ladder.
			out = append(out, ledger.TrackState{
				TrackID: track.ID, Counter: track.Counter, On: track.On, Period: "", Mode: track.Mode(),
				Steps: []ledger.StepState{},
			})
			continue
		}
		value, best, err := trackStateValues(ctx, l.db.Pool, playerID, track, period)
		if err != nil {
			return nil, err
		}
		claims, err := claimsFor(ctx, l.db.Pool, playerID, track.ID, period)
		if err != nil {
			return nil, err
		}
		out = append(out, trackState(track, period, value, best, claims))
	}
	return out, nil
}

// trackState renders one track's ladder given its accumulator's value, the high-water mark a step is
// measured against, and the claims already made.
//
// The two numbers are kept apart on the way through: Value and Best are reported as they are, while
// every comparison goes through rules.Track.Measured, which is the present value for a cumulative
// counter and the mark for a gauge. That is what makes a streak rung "reached" at a peak of 5 even
// after the streak has fallen to 0, and it is the same arithmetic for a track that listens to a
// declared fact: its mark is the best its own row has ever held.
func trackState(track rules.Track, period string, value, best int64, claims []claimed) ledger.TrackState {
	state := ledger.TrackState{
		TrackID: track.ID, Counter: track.Counter, On: track.On, Period: period,
		Value: value, Best: best, Mode: track.Mode(),
		Repeat: track.Repeat, AutoClaim: track.AutoClaim,
	}
	measured := track.Measured(value, best)
	claimedSet := map[[2]int]bool{}
	for _, c := range claims {
		claimedSet[[2]int{c.repetition, c.step}] = true
	}
	// The repetition a player is on is the one the next claim would take; that is the number a
	// client shows as "loop 3".
	repetition, _, _, _ := nextRung(track, claims, measured)
	state.Repetition = repetition

	for i, step := range track.Steps {
		reached := measured >= step.Target+int64(repetition)*lastTarget(track)
		state.Steps = append(state.Steps, ledger.StepState{
			Step:    i,
			Target:  step.Target,
			Class:   step.Class,
			Reached: reached,
			Claimed: claimedSet[[2]int{repetition, i}],
		})
	}
	_, step, target, claimable := nextRung(track, claims, measured)
	if claimable && step < len(state.Steps) {
		state.Steps[step].Claimable = true
		state.Steps[step].Reached = measured >= target
	}
	return state
}

// lastTarget is the ladder's final target, the amount one repetition costs.
func lastTarget(track rules.Track) int64 {
	if len(track.Steps) == 0 {
		return 0
	}
	return track.Steps[len(track.Steps)-1].Target
}

// Claim pays the next reachable rung of a track.
//
// The server decides which rung that is; the caller cannot name one. Two keys make the claim
// safe from both directions: the caller's idempotency key makes a retried request the original
// request, and the progress_claim primary key makes a *second* request for the same rung — a new
// key, a refreshed client — a refusal rather than a second payout.
//
// The claim row is written before the money moves, inside the same transaction, so a grant that
// fails (an unknown class, a stack overflow) leaves the rung unclaimed and claimable.
func (l *Ledger) Claim(ctx context.Context, req ledger.ClaimRequest) (ledger.ClaimResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.ClaimResult{}, err
	}
	set := l.cur()
	// The step pays the player's variant's reward (design/37 §10.3).
	track, ok := set.TrackFor(req.TrackID, l.viewer(ctx, req.PlayerID, l.now()))
	if !ok {
		return ledger.ClaimResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownTrack, req.TrackID)
	}
	period := track.Term.Period(l.now())
	if period == "" {
		return ledger.ClaimResult{}, fmt.Errorf("%w: track %q has no open period", ledger.ErrTrackNotClaimable, req.TrackID)
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.ClaimResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpClaim)
	if err != nil {
		return ledger.ClaimResult{}, err
	}
	if replay {
		var res ledger.ClaimResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.ClaimResult{}, err
		}
		res.Replayed = true
		return res, nil
	}

	claims, err := claimsFor(ctx, tx, req.PlayerID, req.TrackID, period)
	if err != nil {
		return ledger.ClaimResult{}, err
	}
	value, best, err := trackStateValues(ctx, tx, req.PlayerID, track, period)
	if err != nil {
		return ledger.ClaimResult{}, err
	}
	// The claim arithmetic is the same for both modes; only the number it is handed differs, and
	// Measure is the one place that decides which (a gauge measures its peak).
	measured := track.Measured(value, best)
	repetition, step, target, claimable := nextRung(track, claims, measured)
	if !claimable {
		if target == 0 {
			// nextRung answers a zero target only when there is nothing left to claim.
			return ledger.ClaimResult{}, fmt.Errorf("%w: every step of %q is claimed for period %s", ledger.ErrTrackNotClaimable, req.TrackID, period)
		}
		return ledger.ClaimResult{}, fmt.Errorf("%w: %q needs %d and the counter measures %d", ledger.ErrTrackNotClaimable, req.TrackID, target, measured)
	}
	stepDef := track.Steps[step]

	if _, err := tx.Exec(ctx, `
		INSERT INTO progress_claim (player_id, track_id, period, repetition, step_index, step_target, class)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)`,
		req.PlayerID.String(), req.TrackID, period, repetition, step, stepDef.Target, stepDef.Class); err != nil {
		if isUniqueViolation(err) {
			return ledger.ClaimResult{}, fmt.Errorf("%w: %q step %d of period %s was already claimed",
				ledger.ErrTrackNotClaimable, req.TrackID, step, period)
		}
		return ledger.ClaimResult{}, fmt.Errorf("record claim: %w", err)
	}

	resolved, ok := set.Class(stepDef.Class)
	if !ok {
		return ledger.ClaimResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownRewardClass, stepDef.Class)
	}
	grantReq := ledger.GrantRequest{
		PlayerID: req.PlayerID,
		Key:      req.Key,
		Op:       ledger.OpClaim,
		Reason:   "task_claim",
		Ref:      fmt.Sprintf("%s/%s/%d/%d", req.TrackID, period, repetition, step),
		Class:    stepDef.Class,
	}
	granted, err := l.payout(ctx, tx, set, grantReq, resolved)
	if err != nil {
		return ledger.ClaimResult{}, err
	}

	res := ledger.ClaimResult{
		PlayerID:   req.PlayerID,
		TrackID:    req.TrackID,
		Period:     period,
		Step:       step,
		Target:     stepDef.Target,
		Class:      stepDef.Class,
		Balances:   granted.Balances,
		Entries:    granted.Entries,
		Items:      granted.Items,
		Duplicates: granted.Duplicates,
		Instances:  granted.Instances,
	}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.ClaimResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.ClaimResult{}, fmt.Errorf("commit: %w", err)
	}
	for range res.Entries {
		l.rec.EntryAppended(ledger.OpClaim)
	}
	return res, nil
}
