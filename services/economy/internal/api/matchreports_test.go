package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

// The report route is the game server's, and only the game server's: the matchmaker's key writes
// the record that authorises the payout and must not also be able to ask for it.
func TestMatchReportRouteAdmitsOnlyTheGameServer(t *testing.T) {
	for _, rt := range Routes() {
		if rt.Path != InternalPrefix+"/match-reports" {
			continue
		}
		if rt.Method != http.MethodPost || rt.Group != GroupInternal || len(rt.Roles) != 1 || rt.Roles[0] != servicekey.RoleGameServer {
			t.Fatalf("route = %+v, want POST internal, [gameserver]", rt)
		}
		if _, ok := Handlers(Deps{})[rt.Pattern()]; !ok {
			t.Fatal("no handler for the route")
		}
		return
	}
	t.Fatal("no /internal/economy/match-reports route")
}

func TestMatchReportsPassesTheBodyAndAnswersPerPlayer(t *testing.T) {
	f := &fakeLedger{report: ledger.MatchReportResult{MatchID: matchID, Mode: "observe", Players: []ledger.MatchReportPlayerResult{
		{PlayerID: playerID, Status: ledger.ReportApplied, Replayed: true,
			Rewards: []ledger.MatchReportLineResult{{Class: "loot.a", Requested: 9, Paid: 5, Outcome: ledger.LineClamped, Reason: "budget"}}},
	}}}
	rec := serve(t, MatchReports(Deps{Ledger: f}),
		`{"match_id":"`+matchID.String()+`","players":[{"player_id":"`+playerID.String()+`","rewards":[{"class":"loot.a","count":9}]}]}`+"\n", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if f.gotReport.MatchID != matchID || len(f.gotReport.Players) != 1 || f.gotReport.Players[0].Rewards[0] != (ledger.MatchReportLine{Class: "loot.a", Count: 9}) {
		t.Fatalf("ledger got %+v", f.gotReport)
	}
	var out struct {
		MatchID string `json:"match_id"`
		Mode    string `json:"mode"`
		Players []struct {
			PlayerID string `json:"player_id"`
			Status   string `json:"status"`
			Replayed bool   `json:"replayed"`
			Rewards  []struct {
				Class     string `json:"class"`
				Requested int64  `json:"requested"`
				Paid      int64  `json:"paid"`
				Outcome   string `json:"outcome"`
				Reason    string `json:"reason"`
			} `json:"rewards"`
		} `json:"players"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.MatchID != matchID.String() || out.Mode != "observe" || len(out.Players) != 1 ||
		out.Players[0].Status != "applied" || !out.Players[0].Replayed || out.Players[0].Rewards[0].Paid != 5 || out.Players[0].Rewards[0].Reason != "budget" {
		t.Fatalf("response = %s", rec.Body)
	}
}

func TestMatchReportsRefusesBadBodiesBeforeTheLedger(t *testing.T) {
	bodies := map[string]string{
		"an amount":     `{"match_id":"` + matchID.String() + `","players":[{"player_id":"` + playerID.String() + `","rewards":[{"class":"c","count":1,"amount":9}]}]}`,
		"no match id":   `{"players":[]}`,
		"bad match id":  `{"match_id":"x","players":[]}`,
		"bad player id": `{"match_id":"` + matchID.String() + `","players":[{"player_id":"x","rewards":[]}]}`,
		"not json":      `nope`,
		"unknown field": `{"match_id":"` + matchID.String() + `","key":"k","players":[]}`,
	}
	for name, body := range bodies {
		f := &fakeLedger{}
		rec := serve(t, MatchReports(Deps{Ledger: f}), body+"\n", nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
		if f.calls != 0 {
			t.Errorf("%s: the ledger was called", name)
		}
	}
}

func TestMatchReportsAndGrantsMapTheR0Errors(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{ledger.ErrUnknownRewardClass, http.StatusUnprocessableEntity, "unknown_reward_class"},
		{ledger.ErrInvalidRequest, http.StatusBadRequest, "invalid_request"},
		{ledger.ErrGrantRouteClosed, http.StatusConflict, "grant_route_closed"},
		{ledger.ErrRewardBudgetExceeded, http.StatusConflict, "reward_budget_exceeded"},
	}
	body := `{"match_id":"` + matchID.String() + `","players":[{"player_id":"` + playerID.String() + `","rewards":[{"class":"c","count":1}]}]}` + "\n"
	grant := `{"player_id":"` + playerID.String() + `","key":"k","reason":"r","class":"c"}` + "\n"
	for _, c := range cases {
		rec := serve(t, MatchReports(Deps{Ledger: &fakeLedger{err: c.err}}), body, nil)
		if rec.Code != c.status || errorCode(t, rec) != c.code {
			t.Errorf("report %v: %d %s, want %d %s", c.err, rec.Code, errorCode(t, rec), c.status, c.code)
		}
		if c.err == ledger.ErrGrantRouteClosed || c.err == ledger.ErrRewardBudgetExceeded {
			rec := serve(t, Grants(Deps{Ledger: &fakeLedger{err: c.err}}), grant, nil)
			if rec.Code != c.status || errorCode(t, rec) != c.code {
				t.Errorf("grants %v: %d %s, want %d %s", c.err, rec.Code, errorCode(t, rec), c.status, c.code)
			}
		}
	}
}

// /grants and /loot mark their payouts gated, so economy.trust applies to them and to nothing else.
func TestGrantsAndLootAreGated(t *testing.T) {
	f := &fakeLedger{}
	serve(t, Grants(Deps{Ledger: f}), `{"player_id":"`+playerID.String()+`","key":"k","reason":"r","class":"c"}`+"\n", nil)
	if !f.got.Gated {
		t.Error("/grants must set Gated")
	}
	f = &fakeLedger{}
	serve(t, Loot(Deps{Ledger: f}), `{"player_id":"`+playerID.String()+`","match_id":"`+matchID.String()+`","class":"c"}`+"\n", nil)
	if !f.got.Gated {
		t.Error("/loot must set Gated")
	}
}

func TestMatchesAcceptsAnOriginAndRefusesAnUnknownOne(t *testing.T) {
	w := &fakeClaims{}
	rec := serve(t, Matches(Deps{Claims: w}),
		`{"match_id":"`+matchID.String()+`","player_ids":["`+playerID.String()+`"],"source":"s","origin":"p2p_host"}`+"\n", nil)
	if rec.Code != http.StatusNoContent || len(w.got) != 1 || w.got[0].Origin != "p2p_host" {
		t.Fatalf("status %d claims %+v", rec.Code, w.got)
	}
	rec = serve(t, Matches(Deps{Claims: &fakeClaims{}}),
		`{"match_id":"`+matchID.String()+`","player_ids":["`+playerID.String()+`"],"source":"s","origin":"cloud"}`+"\n", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown origin: status %d, want 400", rec.Code)
	}
}
