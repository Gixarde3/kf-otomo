package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Auto-claimed steps.
//
// A track that declares auto_claim pays a step's reward class in the same transaction as the report
// that moved the track past the step's target. Nothing about the payment is new: the step is
// recorded in progress_claim exactly as a player's claim records it (so GET /tasks shows it claimed
// and a later player claim finds nothing to take), the reward goes through the same payout (so every
// ceiling and item rule applies), and the report's idempotency row covers it, so a replayed report
// answers the stored result and pays nothing.
//
// What differs is a refusal. A claim that a ceiling or a catalogue rule refuses is an error the
// player sees; a report that carries an auto-claimed step cannot fail the game server's call for
// that, because the fact is true whether or not the reward could be paid. Each step is therefore
// attempted inside a savepoint: on a refusal the savepoint rolls back (the claim row is gone, so the
// step stays claimable by the player), the refusal is an outcome in the answer, and the report
// carries on. Anything that is not a refusal - the database failing - fails the report and rolls
// everything back, so a retry under the same key is safe.

// maxAutoClaimsPerTrack bounds how many steps one report may pay on one track. A repeating track
// measured by a large value could otherwise owe thousands of repetitions to a single call; the rest
// stay claimable by the player and are paid by the next report that moves the track.
const maxAutoClaimsPerTrack = 64

// autoClaimRecorder is the optional metric surface for auto-claimed steps. It is separate from
// Recorder so a recorder written before auto_claim existed still satisfies Recorder.
type autoClaimRecorder interface {
	AutoClaim(result, code string)
}

// autoClaimRefusal names the code of an error that is a payout's refusal rather than a fault, in the
// words the claim route's errors use.
func autoClaimRefusal(err error) (string, bool) {
	switch {
	case errors.Is(err, ledger.ErrBudgetExceeded):
		return "budget_exceeded", true
	case errors.Is(err, ledger.ErrUnknownRewardClass):
		return "unknown_reward_class", true
	case errors.Is(err, ledger.ErrUnknownItem):
		return "unknown_item", true
	case errors.Is(err, ledger.ErrStackOverflow):
		return "stack_overflow", true
	case errors.Is(err, ledger.ErrInstanceLimit):
		// The step's class would give the player more copies of an instanced item than they may
		// hold (design/33). The report still counts; the step stays unclaimed and is claimable
		// once the player has room.
		return "instance_limit", true
	}
	return "", false
}

// autoClaim pays every step the given tracks have newly reached for one player. Only tracks that
// declare auto_claim are looked at. The caller has already moved the tracks' accumulators inside tx.
func (l *Ledger) autoClaim(ctx context.Context, tx pgx.Tx, set *rules.Set, playerID uuid.UUID, key string,
	tracks []rules.Track) ([]ledger.AutoClaimOutcome, int, error) {
	var out []ledger.AutoClaimOutcome
	entries := 0
	now := l.now()
	for _, track := range tracks {
		if !track.AutoClaim {
			continue
		}
		// A step pays the player's variant's reward (design/37 §10.3).
		track = set.ResolveTrack(track, l.viewer(ctx, playerID, now))
		period := track.Term.Period(now)
		if period == "" {
			continue
		}
		value, best, err := trackStateValues(ctx, tx, playerID, track, period)
		if err != nil {
			return nil, 0, err
		}
		claims, err := claimsFor(ctx, tx, playerID, track.ID, period)
		if err != nil {
			return nil, 0, err
		}
		measured := track.Measured(value, best)
		for paid := 0; paid < maxAutoClaimsPerTrack; paid++ {
			repetition, step, _, claimable := nextRung(track, claims, measured)
			if !claimable {
				break
			}
			outcome := ledger.AutoClaimOutcome{
				TrackID: track.ID, Period: period, Step: step, Target: track.Steps[step].Target,
				Class: track.Steps[step].Class,
			}
			granted, code, taken, err := l.payStep(ctx, tx, set, playerID, key, track, period, repetition, step)
			if err != nil {
				return nil, 0, err
			}
			if !taken {
				// Another transaction claimed this step between our read and our insert: the step is
				// paid, just not by us, so there is nothing to report and nothing more to try.
				break
			}
			if code != "" {
				outcome.Result, outcome.Code = ledger.AutoClaimRefused, code
				out = append(out, outcome)
				// The ladder is walked in order, so a refused step blocks the ones above it.
				break
			}
			outcome.Result = ledger.AutoClaimPaid
			outcome.Balances, outcome.Items, outcome.Duplicates = granted.Balances, granted.Items, granted.Duplicates
			outcome.Instances = granted.Instances
			entries += len(granted.Entries)
			out = append(out, outcome)
			claims = append(claims, claimed{repetition: repetition, step: step})
		}
	}
	return out, entries, nil
}

// payStep records one step as claimed and pays its class inside a savepoint. It answers the payout
// when it paid, a refusal code when a guard or ceiling refused (nothing is then recorded), and
// whether the step was ours to take. An error is a fault, not a refusal.
func (l *Ledger) payStep(ctx context.Context, tx pgx.Tx, set *rules.Set, playerID uuid.UUID, key string,
	track rules.Track, period string, repetition, step int) (ledger.Result, string, bool, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return ledger.Result{}, "", false, fmt.Errorf("savepoint: %w", err)
	}
	stepDef := track.Steps[step]
	if _, err := sp.Exec(ctx, `
		INSERT INTO progress_claim (player_id, track_id, period, repetition, step_index, step_target, class)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)`,
		playerID.String(), track.ID, period, repetition, step, stepDef.Target, stepDef.Class); err != nil {
		_ = sp.Rollback(ctx)
		if isUniqueViolation(err) {
			return ledger.Result{}, "", false, nil
		}
		return ledger.Result{}, "", false, fmt.Errorf("record claim: %w", err)
	}
	resolved, ok := set.Class(stepDef.Class)
	if !ok {
		_ = sp.Rollback(ctx)
		return ledger.Result{}, "unknown_reward_class", true, nil
	}
	granted, err := l.payout(ctx, sp, set, ledger.GrantRequest{
		PlayerID: playerID,
		Key:      key,
		Op:       ledger.OpClaim,
		Reason:   "task_claim",
		Ref:      fmt.Sprintf("%s/%s/%d/%d", track.ID, period, repetition, step),
		Class:    stepDef.Class,
	}, resolved)
	if err != nil {
		_ = sp.Rollback(ctx)
		if code, refusal := autoClaimRefusal(err); refusal {
			return ledger.Result{}, code, true, nil
		}
		return ledger.Result{}, "", false, err
	}
	if err := sp.Commit(ctx); err != nil {
		return ledger.Result{}, "", false, fmt.Errorf("release savepoint: %w", err)
	}
	return granted, "", true, nil
}

// recordAutoClaims counts the outcomes after the commit, so a metric never reports a payment that
// was rolled back, and a paid step's entries are counted as a claim's are.
func (l *Ledger) recordAutoClaims(outcomes []ledger.AutoClaimOutcome, entries int) {
	for i := 0; i < entries; i++ {
		l.rec.EntryAppended(ledger.OpClaim)
	}
	rec, ok := l.rec.(autoClaimRecorder)
	if !ok {
		return
	}
	for _, o := range outcomes {
		rec.AutoClaim(o.Result, o.Code)
	}
}
