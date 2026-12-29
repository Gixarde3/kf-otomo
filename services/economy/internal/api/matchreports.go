package api

import (
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// matchReportBody is the body of POST /internal/economy/match-reports: one finished match, every
// player's earned classes and counts. There is no amount and no key: an amount comes from the class
// (T2) and the key is the match id, so a retried report pays once per (player, match).
type matchReportBody struct {
	MatchID string                  `json:"match_id"`
	Players []matchReportPlayerBody `json:"players"`
}

type matchReportPlayerBody struct {
	PlayerID string                  `json:"player_id"`
	Rewards  []matchReportRewardBody `json:"rewards"`
}

type matchReportRewardBody struct {
	Class string `json:"class"`
	Count int64  `json:"count"`
}

// matchReportResponse is the answer: the mode in force, and one entry per reported player.
type matchReportResponse struct {
	MatchID string                      `json:"match_id"`
	Mode    string                      `json:"mode"`
	Players []matchReportPlayerResponse `json:"players"`
}

// matchReportPlayerResponse is one player's stored result plus whether this call was a replay.
type matchReportPlayerResponse struct {
	Replayed bool `json:"replayed"`
	ledger.MatchReportPlayerResult
}

// MatchReports pays a dedicated server's report of one match (design 32 R0). The route admits the
// game server's key only; the platform's record of the match (T1) is what authorises each player's
// payout, and economy.trust is what bounds it.
//
// A 200 means the request was well formed and each player was either applied or refused; read the
// per-player status. A refused player with retryable=true wrote nothing and may be reported again.
func MatchReports(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body matchReportBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid match report: "+err.Error())
			return
		}
		matchID, err := uuid.Parse(body.MatchID)
		if err != nil || matchID == uuid.Nil() {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "match_id must be a UUID")
			return
		}
		req := ledger.MatchReportRequest{MatchID: matchID, Players: make([]ledger.MatchReportPlayer, 0, len(body.Players))}
		for _, p := range body.Players {
			playerID, err := uuid.Parse(p.PlayerID)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", "every player_id must be a UUID")
				return
			}
			lines := make([]ledger.MatchReportLine, 0, len(p.Rewards))
			for _, l := range p.Rewards {
				lines = append(lines, ledger.MatchReportLine{Class: l.Class, Count: l.Count})
			}
			req.Players = append(req.Players, ledger.MatchReportPlayer{PlayerID: playerID, Rewards: lines})
		}

		res, err := d.Ledger.ReportMatch(r.Context(), req)
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		out := matchReportResponse{MatchID: res.MatchID.String(), Mode: res.Mode, Players: make([]matchReportPlayerResponse, 0, len(res.Players))}
		for _, p := range res.Players {
			out.Players = append(out.Players, matchReportPlayerResponse{Replayed: p.Replayed, MatchReportPlayerResult: p})
		}
		writeJSON(w, out)
	}
}
