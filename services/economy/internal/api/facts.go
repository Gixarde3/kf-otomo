package api

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// factBody is the body of POST /internal/economy/facts: something happened, with the fields the
// rules document declares for that fact.
//
// There is no track, no amount and no reward in it. A game server reports what happened; the
// service decides which tracks listen, whether each condition holds, and what the report measures.
// That split is the same one /progress already has, which is why the two routes share one evaluator.
type factBody struct {
	PlayerID string                     `json:"player_id"`
	Fact     string                     `json:"fact"`
	Fields   map[string]json.RawMessage `json:"fields"`
	Key      string                     `json:"key"`
	Reason   string                     `json:"reason"`
	Ref      string                     `json:"ref"`
}

// Facts records one fact for one player and answers where every listening track stands.
//
// It is keyed by the caller (the match id is the natural key), so a retried report contributes
// once, and the conditions a track declares are checked here — at the wire and at load — rather than
// by the caller, which is what keeps a game from deciding which of its own missions count.
func Facts(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body factBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid fact report: "+err.Error())
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		reason := body.Reason
		if reason == "" {
			reason = "game_fact"
		}
		res, err := d.Ledger.ReportFact(r.Context(), ledger.FactRequest{
			PlayerID: playerID,
			Fact:     body.Fact,
			Fields:   body.Fields,
			Key:      body.Key,
			Reason:   reason,
			Ref:      body.Ref,
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		if !res.Replayed && d.Logger != nil {
			for _, o := range res.Triggers {
				if o.Result != ledger.TriggerRefused {
					continue
				}
				// The fact is recorded; the mint the trigger wanted was refused by a guard. Worth a
				// line (a mint_limited here is a design working, a class_not_allowed is a document
				// that needs fixing) but not a failure of the report.
				d.Logger.LogAttrs(r.Context(), slog.LevelWarn, "entitlement trigger refused",
					slog.String("fact", res.Fact),
					slog.Int("trigger", o.Index),
					slog.String("kind", o.Kind),
					slog.String("code", o.Code),
					slog.String("request_id", RequestID(r.Context())),
				)
			}
		}
		if !res.Replayed {
			logRefusedAutoClaims(d, r, res.AutoClaims)
		}
		writeJSON(w, factResponse{FactResult: res, Replayed: res.Replayed})
	}
}

type factResponse struct {
	ledger.FactResult
	Replayed bool `json:"replayed"`
}

// logRefusedAutoClaims logs each auto-claimed step a guard or ceiling refused. The report is
// recorded and the step stays claimable, so it is a warning and not a failure: a budget_exceeded here
// is a design working, an unknown_reward_class is a document that needs fixing.
func logRefusedAutoClaims(d Deps, r *http.Request, outcomes []ledger.AutoClaimOutcome) {
	if d.Logger == nil {
		return
	}
	for _, o := range outcomes {
		if o.Result != ledger.AutoClaimRefused {
			continue
		}
		d.Logger.LogAttrs(r.Context(), slog.LevelWarn, "auto-claimed step refused",
			slog.String("track", o.TrackID),
			slog.String("period", o.Period),
			slog.Int("step", o.Step),
			slog.String("class", o.Class),
			slog.String("code", o.Code),
			slog.String("request_id", RequestID(r.Context())),
		)
	}
}
