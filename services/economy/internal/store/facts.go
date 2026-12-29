package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Facts: the general form of a counter.
//
// A game server reports that something happened, with the fields the rules document declares for
// that fact. The service decides which tracks listen to it, whether this report meets each track's
// condition, and what one matching report adds to it. The caller never names a track, an amount or
// a reward class, so the same split as /progress holds: a game server can move a number, and only a
// player claim turns a number into value.
//
// A counter is the special case and keeps its own table. `counter.<name>.advanced` is an implicit
// fact whose single field is `value`, so /progress is sugar over this path while the accumulated
// value stays in progress_counter — which is what a live deployment's existing rows already hold.

// ReportFact records one fact for one player and returns where every listening track stands.
//
// It is keyed by the caller: the match id is the natural key, so a retried report contributes once.
// Concurrent reports under the same key serialise on the idempotency row, and the second one
// replays the first one's answer instead of contributing again.
func (l *Ledger) ReportFact(ctx context.Context, req ledger.FactRequest) (ledger.FactResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.FactResult{}, err
	}
	set := l.cur()
	values, err := set.ValidateFact(req.Fact, req.Fields)
	if err != nil {
		return ledger.FactResult{}, factRefusal(err)
	}
	// An expression reads who reported the fact and when it is evaluated (rules/expr.go).
	values = values.WithContext(req.PlayerID.String(), l.now())
	outcomes, planned := planTriggers(set, req.Fact, req.Key, values)
	playerRefusal, err := l.checkTriggerPlayer(ctx, req.PlayerID, req.Key, planned)
	if err != nil {
		return ledger.FactResult{}, err
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.FactResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpFact)
	if err != nil {
		return ledger.FactResult{}, err
	}
	if replay {
		var res ledger.FactResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.FactResult{}, err
		}
		res.Replayed = true
		return res, nil
	}

	now := l.now()
	// The report itself is kept for replay (design/44 §5): progress rows hold totals, and a changed
	// condition or formula has to be judged against the fields.
	if err := recordFactReport(ctx, tx, req, set.Release()); err != nil {
		return ledger.FactResult{}, err
	}
	tracks, err := l.applyFact(ctx, tx, set, req.PlayerID, req.Fact, values, now)
	if err != nil {
		return ledger.FactResult{}, err
	}
	claims, entries, err := l.autoClaim(ctx, tx, set, req.PlayerID, req.Key, set.TracksForFact(req.Fact))
	if err != nil {
		return ledger.FactResult{}, err
	}
	if err := l.runTriggers(ctx, tx, set, req.PlayerID, req.Fact, req.Key, values, outcomes, planned, playerRefusal, now); err != nil {
		return ledger.FactResult{}, err
	}
	res := ledger.FactResult{
		PlayerID:   req.PlayerID,
		Fact:       req.Fact,
		Tracks:     tracks,
		Triggers:   outcomes,
		AutoClaims: claims,
		Key:        req.Key,
	}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.FactResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.FactResult{}, fmt.Errorf("commit: %w", err)
	}
	l.recordTriggers(outcomes)
	l.recordAutoClaims(claims, entries)
	return res, nil
}

// applyFact evaluates one decoded report against every track listening to the fact and moves each
// track's accumulator. It is the one place both /facts and /progress go through, which is what
// makes a counter a fact and not a second mechanism.
func (l *Ledger) applyFact(ctx context.Context, tx pgx.Tx, set *rules.Set, playerID uuid.UUID, fact string, values rules.Values, now time.Time) ([]ledger.TrackProgress, error) {
	out := make([]ledger.TrackProgress, 0, 2)
	// A counter's row is shared by every track on that counter and period, so the increment is
	// applied once per (counter, period) and the tracks read the same new value. Incrementing per
	// track would count one report twice for two lifetime ladders on the same counter.
	byCounter := map[string]int64{}
	for _, track := range set.TracksForFact(fact) {
		period := track.Term.Period(now)
		if period == "" {
			// The track's window has closed: progress made now belongs to no period.
			continue
		}
		matched := track.When == nil || track.When.Match(values)
		var contribution int64
		step := rules.StreakUnchanged
		switch {
		case matched && track.Streaks():
			step = track.Measure.Streak.Step(values)
		case matched:
			c, err := track.Measure.Contribution(values)
			if err != nil {
				return nil, factRefusal(fmt.Errorf("track %q: %w", track.ID, err))
			}
			if c < 0 {
				// progress_fact.value is non-negative, like progress_counter: a negative measure
				// would be a 500 from the CHECK, and clamping it would silently pay for a report
				// the track cannot represent.
				return nil, fmt.Errorf("%w: track %q measures %d from %s; a track's value cannot be negative",
					ledger.ErrInvalidFactField, track.ID, c, track.Measure.Kind())
			}
			contribution = c
		}

		var value, best int64
		var err error
		if track.Counter != "" {
			// A gauge is set, never added to, and this path adds. A document may declare a
			// counter's implicit fact explicitly, so without this the facts route would be the
			// back door the progress route refuses by name: adding one to a streak counts wins
			// rather than consecutive wins.
			if mode := set.CounterMode(track.Counter); mode != rules.ModeCumulative {
				return nil, fmt.Errorf("%w: counter %q is %s; POST /internal/economy/progress/gauge sets it",
					ledger.ErrCounterMode, track.Counter, mode)
			}
			key := track.Counter + "\x00" + period
			if got, done := byCounter[key]; done {
				value = got
			} else if matched {
				value, _, err = addProgress(ctx, tx, playerID, track.Counter, period, contribution)
				byCounter[key] = value
			} else {
				value, err = counterValue(ctx, tx, playerID, track.Counter, period)
				byCounter[key] = value
			}
		} else if track.Streaks() {
			value, best, err = accumulateStreak(ctx, tx, playerID, track, period, step)
		} else {
			value, err = accumulateFact(ctx, tx, playerID, track, period, contribution, matched)
		}
		if err != nil {
			return nil, err
		}
		if !track.Streaks() {
			// A streak's mark came back with its row; every other track's is its best across periods.
			best, err = bestValue(ctx, tx, playerID, track)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, ledger.TrackProgress{TrackID: track.ID, Period: period, Value: value, Best: best})
	}
	return out, nil
}

// accumulateFact moves one fact track's row and returns the period's new value.
//
// count and sum add; max keeps the largest, which is what makes "your longest match" an
// accumulator rather than a sum. A report that failed the track's condition writes nothing, so a
// non-matching event cannot move a max to zero.
func accumulateFact(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, track rules.Track, period string, contribution int64, matched bool) (int64, error) {
	if !matched {
		return factValue(ctx, tx, playerID, track.ID, period)
	}
	statement := `
		INSERT INTO progress_fact (player_id, track_id, period, value, best)
		VALUES ($1::uuid, $2, $3, $4, $4)
		ON CONFLICT (player_id, track_id, period)
		DO UPDATE SET value = progress_fact.value + EXCLUDED.value,
		              best  = GREATEST(progress_fact.best, progress_fact.value + EXCLUDED.value),
		              updated_at = now()
		RETURNING value`
	if track.Measure != nil && track.Measure.Max != nil {
		statement = `
		INSERT INTO progress_fact (player_id, track_id, period, value, best)
		VALUES ($1::uuid, $2, $3, $4, $4)
		ON CONFLICT (player_id, track_id, period)
		DO UPDATE SET value = GREATEST(progress_fact.value, EXCLUDED.value),
		              best  = GREATEST(progress_fact.best, progress_fact.value, EXCLUDED.value),
		              updated_at = now()
		RETURNING value`
	}
	var value int64
	if err := tx.QueryRow(ctx, statement, playerID.String(), track.ID, period, contribution).Scan(&value); err != nil {
		return 0, fmt.Errorf("record fact progress: %w", err)
	}
	return value, nil
}

// accumulateStreak moves one streak track's row and returns the period's present run and its peak.
//
// What a report does to the run (continue, reset, nothing) is decided from the report's own fields
// before the database is touched, so the write is a single upsert that adds to, or zeroes, the value
// the database holds. There is no read-then-set for two reports to race on: the row's lock is taken by
// the upsert itself, the increment is applied to whatever value that lock found, and so twenty
// concurrent reports of a continuing condition reach twenty.
//
// A reset is written even when the player has no row yet (a row at zero is a run that has not
// started), and an unchanged report writes nothing.
func accumulateStreak(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, track rules.Track, period string, step int) (int64, int64, error) {
	var statement string
	switch step {
	case rules.StreakContinue:
		statement = `
		INSERT INTO progress_fact (player_id, track_id, period, value, best)
		VALUES ($1::uuid, $2, $3, 1, 1)
		ON CONFLICT (player_id, track_id, period)
		DO UPDATE SET value = progress_fact.value + 1,
		              best  = GREATEST(progress_fact.best, progress_fact.value + 1),
		              updated_at = now()
		RETURNING value, GREATEST(best, value)`
	case rules.StreakReset:
		statement = `
		INSERT INTO progress_fact (player_id, track_id, period, value, best)
		VALUES ($1::uuid, $2, $3, 0, 0)
		ON CONFLICT (player_id, track_id, period)
		DO UPDATE SET value = 0,
		              best  = GREATEST(progress_fact.best, progress_fact.value),
		              updated_at = now()
		RETURNING value, GREATEST(best, value)`
	default:
		return factState(ctx, tx, playerID, track.ID, period)
	}
	var value, best int64
	if err := tx.QueryRow(ctx, statement, playerID.String(), track.ID, period).Scan(&value, &best); err != nil {
		return 0, 0, fmt.Errorf("record streak: %w", err)
	}
	return value, best, nil
}

// factState reads one fact track's value and its row's own high-water mark for one period, both zero
// when there is no row. It is what a streak is measured by; every other fact track's mark is
// bestValue, across periods.
func factState(ctx context.Context, q rowQuerier, playerID uuid.UUID, trackID, period string) (int64, int64, error) {
	var value, best int64
	err := q.QueryRow(ctx, `
		SELECT value, GREATEST(best, value) FROM progress_fact
		WHERE player_id = $1::uuid AND track_id = $2 AND period = $3`,
		playerID.String(), trackID, period).Scan(&value, &best)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("read fact progress: %w", err)
	}
	return value, best, nil
}

// factValue reads one fact track's value for one period, zero when there is no row.
func factValue(ctx context.Context, q rowQuerier, playerID uuid.UUID, trackID, period string) (int64, error) {
	var value int64
	err := q.QueryRow(ctx, `
		SELECT value FROM progress_fact
		WHERE player_id = $1::uuid AND track_id = $2 AND period = $3`,
		playerID.String(), trackID, period).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read fact progress: %w", err)
	}
	return value, nil
}

// trackValue reads whatever accumulator a track uses: the shared counter row for a legacy track,
// its own row for a fact track. Claims and the player's task list both read through it, so a fact
// track is claimable by exactly the same arithmetic as a counter track.
func trackValue(ctx context.Context, q rowQuerier, playerID uuid.UUID, track rules.Track, period string) (int64, error) {
	if track.Counter != "" {
		return counterValue(ctx, q, playerID, track.Counter, period)
	}
	return factValue(ctx, q, playerID, track.ID, period)
}

// bestValue is the highest value a track has ever held in any period. For a lifetime track that is
// its current value; for a daily or weekly track it is the best day or week so far.
func bestValue(ctx context.Context, q rowQuerier, playerID uuid.UUID, track rules.Track) (int64, error) {
	var best int64
	var err error
	if track.Counter != "" {
		err = q.QueryRow(ctx, `
			SELECT COALESCE(MAX(value), 0) FROM progress_counter
			WHERE player_id = $1::uuid AND counter = $2`,
			playerID.String(), track.Counter).Scan(&best)
	} else {
		err = q.QueryRow(ctx, `
			SELECT COALESCE(MAX(value), 0) FROM progress_fact
			WHERE player_id = $1::uuid AND track_id = $2`,
			playerID.String(), track.ID).Scan(&best)
	}
	if err != nil {
		return 0, fmt.Errorf("read best progress: %w", err)
	}
	return best, nil
}

// factRefusal translates the rules package's refusal onto the ledger's sentinels, so the API's one
// error table maps every facts refusal without importing the rules package's errors as well.
func factRefusal(err error) error {
	switch {
	case errors.Is(err, rules.ErrUnknownFact):
		return fmt.Errorf("%w: %v", ledger.ErrUnknownFact, err)
	case errors.Is(err, rules.ErrUnknownFactField):
		return fmt.Errorf("%w: %v", ledger.ErrUnknownFactField, err)
	case errors.Is(err, rules.ErrMissingFactField):
		return fmt.Errorf("%w: %v", ledger.ErrMissingFactField, err)
	case errors.Is(err, rules.ErrInvalidFactField):
		return fmt.Errorf("%w: %v", ledger.ErrInvalidFactField, err)
	}
	return err
}

// recordFactReport keeps one accepted report's fields for the replay window.
func recordFactReport(ctx context.Context, tx pgx.Tx, req ledger.FactRequest, release string) error {
	fields, err := json.Marshal(req.Fields)
	if err != nil {
		return fmt.Errorf("encode fact fields: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO fact_report (player_id, key, fact, fields, release) VALUES ($1::uuid, $2, $3, $4::jsonb, $5)
		ON CONFLICT (player_id, key) DO NOTHING`,
		req.PlayerID.String(), req.Key, req.Fact, string(fields), release); err != nil {
		return fmt.Errorf("record fact report: %w", err)
	}
	return nil
}
