package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Skip reasons a trigger reports.
const (
	skipWhen   = "when_not_met"
	skipNoPick = "no_pick_matched"
)

// plannedMint is a trigger whose condition and pick are decided and that will try to mint.
type plannedMint struct {
	trigger rules.EntitlementTrigger
	pick    rules.TriggerPick
}

// planTriggers decides, from the report alone, what each trigger listening to the fact will do:
// the outcomes already known (skips) and the mints still to attempt. It touches no database.
func planTriggers(set *rules.Set, fact, factKey string, values rules.Values) ([]ledger.TriggerOutcome, []plannedMint) {
	triggers := set.TriggersForFact(fact)
	if len(triggers) == 0 {
		return nil, nil
	}
	outcomes := make([]ledger.TriggerOutcome, 0, len(triggers))
	var planned []plannedMint
	for _, t := range triggers {
		o := ledger.TriggerOutcome{Index: t.Index, Kind: t.Kind}
		switch pick, ok := t.ChooseFor(values, factKey); {
		case !t.Matches(values):
			o.Result, o.Code = ledger.TriggerSkipped, skipWhen
		case !ok:
			o.Result, o.Code = ledger.TriggerSkipped, skipNoPick
		default:
			o.Result = "" // decided when the mint is attempted
			planned = append(planned, plannedMint{trigger: t, pick: pick})
		}
		outcomes = append(outcomes, o)
	}
	return outcomes, planned
}

// triggerKey derives a trigger's mint key from the fact's key and the trigger's index, so
// re-reporting a fact derives the same key and mints nothing new. A fact key too long to carry the
// prefix is hashed; the result is a valid key either way.
func triggerKey(factKey string, index int) string {
	key := fmt.Sprintf("trg:%d:%s", index, factKey)
	if len(key) <= ledger.MaxKeyLength {
		return key
	}
	sum := sha256.Sum256([]byte(factKey))
	return fmt.Sprintf("trg:%d:h:%s", index, hex.EncodeToString(sum[:16]))
}

// triggerRefusal names the code of an error that is a guard's answer rather than a fault. Anything
// else (a database error) is not a refusal and aborts the report.
func triggerRefusal(err error) (string, bool) {
	switch {
	case errors.Is(err, entitlement.ErrClassNotAllowed):
		return "class_not_allowed", true
	case errors.Is(err, entitlement.ErrOutOfRange):
		return "available_at_out_of_range", true
	case errors.Is(err, entitlement.ErrMintLimited):
		return "mint_limited", true
	case errors.Is(err, entitlement.ErrCap):
		return "entitlement_cap", true
	case errors.Is(err, entitlement.ErrPlayerNotFound):
		return "player_not_found", true
	case errors.Is(err, entitlement.ErrKindUnknown):
		return "kind_unknown", true
	case errors.Is(err, entitlement.ErrClassUnknown):
		return "class_unknown", true
	case errors.Is(err, entitlement.ErrKeyReused):
		return "idempotency_key_reused", true
	}
	return "", false
}

// checkTriggerPlayer asks identity about the player once, before the transaction opens, and only
// when a mint is planned and the fact key is new (a replay mints nothing and asks nothing). It
// returns the refusal to give every planned mint, or an error when identity could not answer: the
// report then fails with nothing recorded, and a retry under the same key is safe.
func (l *Ledger) checkTriggerPlayer(ctx context.Context, playerID uuid.UUID, key string, planned []plannedMint) (refusal error, err error) {
	if len(planned) == 0 || l.players == nil {
		return nil, nil
	}
	var exists bool
	if err := l.db.Pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM idempotency WHERE player_id = $1::uuid AND key = $2)`,
		playerID.String(), key).Scan(&exists); err != nil {
		return nil, fmt.Errorf("read idempotency row: %w", err)
	}
	if exists {
		return nil, nil
	}
	switch cerr := l.players.CheckPlayer(ctx, playerID); {
	case cerr == nil:
		return nil, nil
	case errors.Is(cerr, entitlement.ErrPlayerNotFound):
		return cerr, nil
	default:
		if !errors.Is(cerr, entitlement.ErrPlayersUnavailable) {
			cerr = fmt.Errorf("%w: %v", entitlement.ErrPlayersUnavailable, cerr)
		}
		return nil, cerr
	}
}

// runTriggers attempts every planned mint inside the fact's transaction and fills in the outcomes.
// A guard's refusal is recorded as the trigger's outcome and the transaction carries on; anything
// that is not a refusal is returned and rolls the whole report back.
func (l *Ledger) runTriggers(ctx context.Context, tx pgx.Tx, set *rules.Set, playerID uuid.UUID, fact, factKey string, values rules.Values,
	outcomes []ledger.TriggerOutcome, planned []plannedMint, playerRefusal error, now time.Time) error {
	byIndex := map[int]*ledger.TriggerOutcome{}
	for i := range outcomes {
		byIndex[outcomes[i].Index] = &outcomes[i]
	}
	for _, p := range planned {
		o := byIndex[p.trigger.Index]
		o.Class = p.pick.Class
		availableAt := now.Add(p.pick.Delay).UTC()
		var (
			row entitlement.Entitlement
			err error
		)
		if playerRefusal != nil {
			err = playerRefusal
		} else {
			meta, merr := triggerMeta(fact, p.trigger, values)
			if merr != nil {
				o.Result, o.Code = ledger.TriggerRefused, "meta_too_large"
				continue
			}
			row, err = mintTx(ctx, tx, set, now, entitlement.CreateRequest{
				PlayerID:    playerID,
				Kind:        p.trigger.Kind,
				Rule:        p.pick.Class,
				Source:      "trigger:" + fact,
				AvailableAt: availableAt,
				Meta:        meta,
				Key:         triggerKey(factKey, p.trigger.Index),
			})
		}
		if err != nil {
			code, refusal := triggerRefusal(err)
			if !refusal {
				return err
			}
			o.Result, o.Code = ledger.TriggerRefused, code
			continue
		}
		o.Result = ledger.TriggerMinted
		id := row.ID
		at := row.AvailableAt
		o.EntitlementID, o.AvailableAt = &id, &at
	}
	return nil
}

// triggerMeta builds a minted row's meta: the fact and trigger index, plus each field the trigger
// copies from the report. A timestamp is written as RFC 3339 in UTC. The result is bounded by
// entitlement.MaxMetaBytes; one over it is an error, which the caller records as a refusal.
func triggerMeta(fact string, t rules.EntitlementTrigger, values rules.Values) ([]byte, error) {
	m := map[string]any{"fact": fact, "trigger": t.Index}
	for _, name := range t.Meta {
		v, ok := values[name]
		if !ok {
			continue
		}
		switch v.Type {
		case rules.FieldBoolean:
			m[name] = v.Bool
		case rules.FieldText:
			m[name] = v.Text
		case rules.FieldInteger:
			m[name] = v.Int
		case rules.FieldNumber:
			m[name] = v.Num
		case rules.FieldTimestamp:
			m[name] = v.Time.UTC().Format(time.RFC3339Nano)
		}
	}
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(body) > entitlement.MaxMetaBytes {
		return nil, fmt.Errorf("meta is %d bytes; at most %d", len(body), entitlement.MaxMetaBytes)
	}
	return body, nil
}

// recordTriggers counts the outcomes after the commit, so a metric never reports a mint that was
// rolled back.
func (l *Ledger) recordTriggers(outcomes []ledger.TriggerOutcome) {
	for _, o := range outcomes {
		l.rec.EntitlementTrigger(o.Result, o.Code)
	}
}
