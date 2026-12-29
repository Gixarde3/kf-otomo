package api

import (
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// progressBody is the body of POST /internal/economy/progress: a counter advanced by a game fact.
//
// There is no amount, no class and no player-facing reward in it. A game server can move a counter;
// what a counter is worth is a track's step, and a player claims that on their own plane. That
// split is what stops this route from being a payout route with fewer checks.
type progressBody struct {
	PlayerID string `json:"player_id"`
	Counter  string `json:"counter"`
	Delta    int64  `json:"delta"`
	Key      string `json:"key"`
	Reason   string `json:"reason"`
	Ref      string `json:"ref"`
}

// Progress advances a counter for a player. It is keyed by the caller — the match id is the natural
// key, so a retried match-end report counts once — and it answers where each listening track stands
// afterwards, which is all a game server needs to decide whether to tell the client "mission
// complete".
func Progress(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body progressBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid progress report: "+err.Error())
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		reason := body.Reason
		if reason == "" {
			reason = "game_progress"
		}
		res, err := d.Ledger.ReportProgress(r.Context(), ledger.ProgressRequest{
			PlayerID: playerID,
			Counter:  body.Counter,
			Delta:    body.Delta,
			Key:      body.Key,
			Reason:   reason,
			Ref:      body.Ref,
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		if !res.Replayed {
			logRefusedAutoClaims(d, r, res.AutoClaims)
		}
		writeJSON(w, progressResponse{ProgressResult: res, Replayed: res.Replayed})
	}
}

type progressResponse struct {
	ledger.ProgressResult
	Replayed bool `json:"replayed"`
}

// gaugeBody is the body of POST /internal/economy/progress/gauge: the present value of a counter that
// is set rather than added to.
//
// There is no `delta` and the strict decoder refuses one, so a caller that sends the wrong route's
// field is told rather than having it ignored; the ledger refuses the wrong route as well, because a
// game server that resolved the path from a counter's name can still be running last release's code.
type gaugeBody struct {
	PlayerID string `json:"player_id"`
	Counter  string `json:"counter"`
	Value    int64  `json:"value"`
	Key      string `json:"key"`
	Reason   string `json:"reason"`
	Ref      string `json:"ref"`
}

// GaugeValue sets a gauge counter for a player: a current run length, a rank position, anything whose
// present value the game server knows better than this service does.
//
// The answer carries both numbers for every track on the counter — the value just set and the
// high-water mark it may have lifted — because a step's target is compared against the mark: it is
// how a game server knows that this win completed a "five wins in a row" rung even though the streak
// later ends at four.
func GaugeValue(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body gaugeBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid gauge report: "+err.Error())
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		reason := body.Reason
		if reason == "" {
			reason = "game_progress"
		}
		res, err := d.Ledger.SetGauge(r.Context(), ledger.GaugeRequest{
			PlayerID: playerID,
			Counter:  body.Counter,
			Value:    body.Value,
			Key:      body.Key,
			Reason:   reason,
			Ref:      body.Ref,
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		if !res.Replayed {
			logRefusedAutoClaims(d, r, res.AutoClaims)
		}
		writeJSON(w, gaugeResponse{GaugeResult: res, Replayed: res.Replayed})
	}
}

type gaugeResponse struct {
	ledger.GaugeResult
	Replayed bool `json:"replayed"`
}
