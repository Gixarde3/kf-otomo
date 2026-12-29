package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// The facts route at the wire: what a game server sends, what reaches the ledger, and which status
// each refusal answers. The evaluation behind it is proved in internal/store against Postgres.

// TestFactsCarriesTheDeclaredFields: a report names the fact and its fields and nothing else; the
// handler passes them through and defaults the reason.
func TestFactsCarriesTheDeclaredFields(t *testing.T) {
	f := &fakeLedger{fact: ledger.FactResult{
		PlayerID: playerID,
		Fact:     "match.ended",
		Key:      "match-1",
		Tracks:   []ledger.TrackProgress{{TrackID: "flag.wins", Period: "all", Value: 1, Best: 1}},
	}}
	body := `{"player_id":"` + playerID.String() + `","fact":"match.ended",` +
		`"fields":{"won":true,"mode":"flag","score":1200},` +
		`"key":"match-1","ref":"lobby:7"}` + "\n"

	rec := serve(t, Facts(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	got := f.gotFact
	if got.Fact != "match.ended" || got.PlayerID != playerID || got.Key != "match-1" || got.Ref != "lobby:7" {
		t.Errorf("ledger request = %+v, want the report's fact, player, key and ref", got)
	}
	if got.Reason != "game_fact" {
		t.Errorf("reason = %q, want the game_fact default", got.Reason)
	}
	var won bool
	if err := json.Unmarshal(got.Fields["won"], &won); err != nil || !won {
		t.Errorf("fields.won = %s, want true", got.Fields["won"])
	}
	if _, ok := got.Fields["winner"]; ok {
		t.Error("the handler invented a field")
	}
}

// TestFactsRefusesAnUnknownFactAsUnprocessable: a fact the rules document does not declare is a 422
// naming the fact, not a 500 and not a silently empty write.
func TestFactsRefusesAnUnknownFactAsUnprocessable(t *testing.T) {
	f := &fakeLedger{err: ledger.ErrUnknownFact}
	body := `{"player_id":"` + playerID.String() + `","fact":"match.finished","fields":{},"key":"k"}` + "\n"

	rec := serve(t, Facts(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code != "unknown_fact" {
		t.Errorf("code = %q, want unknown_fact", code)
	}
}

// TestFactsRefusesAnUnknownFieldAsBadRequest: a field the fact does not declare is the caller's
// mistake, so it is a 400 — the same status a malformed body gets.
func TestFactsRefusesAnUnknownFieldAsBadRequest(t *testing.T) {
	f := &fakeLedger{err: ledger.ErrUnknownFactField}
	body := `{"player_id":"` + playerID.String() + `","fact":"match.ended",` +
		`"fields":{"winner":"me"},"key":"k"}` + "\n"

	rec := serve(t, Facts(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code != "unknown_fact_field" {
		t.Errorf("code = %q, want unknown_fact_field", code)
	}
}

// TestFactsRefusesAnAmountAtTheTopLevel: like /progress, the route has no amount or reward field. A
// caller that thinks it is naming what the report pays finds out at the door.
func TestFactsRefusesAnAmountAtTheTopLevel(t *testing.T) {
	f := &fakeLedger{}
	body := `{"player_id":"` + playerID.String() + `","fact":"match.ended","fields":{},` +
		`"key":"k","amount":500000}` + "\n"

	rec := serve(t, Facts(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if f.calls != 0 {
		t.Error("the ledger was called for a body it should have refused")
	}
}

// TestFactsAnswerListsWhatEachTriggerDid: the per-trigger results reach the caller as the ledger
// reported them, a refusal included, and the report is still a 200.
func TestFactsAnswerListsWhatEachTriggerDid(t *testing.T) {
	id := uuid.New()
	f := &fakeLedger{fact: ledger.FactResult{
		PlayerID: playerID, Fact: "match_end", Key: "m-1",
		Triggers: []ledger.TriggerOutcome{
			{Index: 0, Kind: "daily.box", Result: ledger.TriggerMinted, EntitlementID: &id, Class: "small"},
			{Index: 1, Kind: "event.mail", Result: ledger.TriggerSkipped, Code: "when_not_met"},
			{Index: 2, Kind: "single", Result: ledger.TriggerRefused, Class: "small", Code: "mint_limited"},
		},
	}}
	body := `{"player_id":"` + playerID.String() + `","fact":"match_end","fields":{},"key":"m-1"}` + "\n"
	rec := serve(t, Facts(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Triggers []map[string]any `json:"triggers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Triggers) != 3 {
		t.Fatalf("triggers = %+v, %v", got.Triggers, err)
	}
	if got.Triggers[0]["result"] != "minted" || got.Triggers[0]["entitlement_id"] != id.String() ||
		got.Triggers[1]["result"] != "skipped" || got.Triggers[2]["result"] != "refused" || got.Triggers[2]["code"] != "mint_limited" {
		t.Errorf("triggers = %+v", got.Triggers)
	}
}

// A fact whose trigger cannot verify the player is a 503 with nothing recorded, not a 500.
func TestFactsIdentityUnavailableIs503(t *testing.T) {
	f := &fakeLedger{err: entitlement.ErrPlayersUnavailable}
	body := `{"player_id":"` + playerID.String() + `","fact":"match_end","fields":{},"key":"k"}` + "\n"
	rec := serve(t, Facts(Deps{Ledger: f}), body, nil)
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "identity_unavailable" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}
