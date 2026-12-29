package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

// The gauge route at the wire (2026-11-03).
//
// The handler's job is small: refuse a body with the wrong shape, pass the value through untouched,
// and map the ledger's refusals onto the COM-5 codes. What a gauge *means* is proved in
// internal/store; these cases are about a caller being told which route fits.

// TestGaugeRouteIsRegisteredForTheGameServer: the route exists, is internal, and admits the game
// server — the caller that knows a streak the moment a match ends. It is not a staff or player route:
// a client does not get to state its own streak.
func TestGaugeRouteIsRegisteredForTheGameServer(t *testing.T) {
	pattern := http.MethodPost + " " + InternalPrefix + "/progress/gauge"
	var route Route
	found := false
	for _, rt := range Routes() {
		if rt.Pattern() == pattern {
			route, found = rt, true
		}
	}
	if !found {
		t.Fatalf("no %s route", pattern)
	}
	if route.Group != GroupInternal {
		t.Errorf("%s is group %s, want internal", pattern, route.Group)
	}
	if !slices.Contains(route.Roles, servicekey.RoleGameServer) {
		t.Errorf("%s does not admit the game server: %v", pattern, route.Roles)
	}
}

// TestGaugeRefusesADelta: the gauge body carries `value`, so a `delta` is an unknown field and the
// strict decoder refuses it rather than dropping it. A caller that sent a delta to this route meant
// the other one, and being told is better than being ignored.
func TestGaugeRefusesADelta(t *testing.T) {
	f := &fakeLedger{}
	rec := serve(t, GaugeValue(Deps{Ledger: f}),
		`{"player_id":"`+playerID.String()+`","counter":"battle.streak","delta":1,"key":"k"}`+"\n", nil)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if code := errorCode(t, rec); code != "invalid_body" {
		t.Errorf("code = %q, want invalid_body", code)
	}
	if f.calls != 0 {
		t.Error("the ledger was called for a body the handler should have refused")
	}
}

// TestGaugePassesZeroThrough: zero is a legal value — it is what a streak is after a loss — and the
// answer carries both numbers, so a client can show "on a streak of 0, best 5" without a second call.
func TestGaugePassesZeroThrough(t *testing.T) {
	f := &fakeLedger{gauge: ledger.GaugeResult{
		PlayerID: playerID,
		Counter:  "battle.streak",
		Key:      "m-1",
		Tracks: []ledger.TrackProgress{
			{TrackID: "streak.peak", Period: "all", Value: 0, Best: 5},
		},
	}}
	rec := serve(t, GaugeValue(Deps{Ledger: f}),
		`{"player_id":"`+playerID.String()+`","counter":"battle.streak","value":0,"key":"m-1"}`+"\n", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if f.gotGauge.Value != 0 {
		t.Errorf("the ledger was handed value %d, want 0", f.gotGauge.Value)
	}
	if f.gotGauge.Counter != "battle.streak" {
		t.Errorf("counter = %q, want battle.streak", f.gotGauge.Counter)
	}
	if f.gotGauge.Reason != "game_progress" {
		t.Errorf("reason = %q, want the default game_progress", f.gotGauge.Reason)
	}

	var body struct {
		Replayed bool `json:"replayed"`
		Tracks   []struct {
			Value int64 `json:"value"`
			Best  int64 `json:"best"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode answer %q: %v", rec.Body.String(), err)
	}
	if body.Replayed {
		t.Error("a first set answered as a replay")
	}
	if len(body.Tracks) != 1 || body.Tracks[0].Value != 0 || body.Tracks[0].Best != 5 {
		t.Errorf("tracks = %+v, want one track with value 0 and best 5", body.Tracks)
	}
}

// TestGaugeMapsTheModeRefusal: a value sent to a cumulative counter answers a named code, not a 500
// and not a coerced write. The code is the one a game server's retry logic can branch on.
func TestGaugeMapsTheModeRefusal(t *testing.T) {
	rec := serve(t, GaugeValue(Deps{Ledger: &fakeLedger{err: ledger.ErrCounterMode}}),
		`{"player_id":"`+playerID.String()+`","counter":"battle.win","value":3,"key":"k"}`+"\n", nil)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	if code := errorCode(t, rec); code != "counter_mode_mismatch" {
		t.Errorf("code = %q, want counter_mode_mismatch", code)
	}

	// A negative value is the ledger's own shape refusal, and it keeps the invalid_request code.
	rec = serve(t, GaugeValue(Deps{Ledger: &fakeLedger{err: ledger.ErrInvalidRequest}}),
		`{"player_id":"`+playerID.String()+`","counter":"battle.streak","value":-1,"key":"k"}`+"\n", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a negative value answered %d, want 400", rec.Code)
	}
	if code := errorCode(t, rec); code != "invalid_request" {
		t.Errorf("code = %q, want invalid_request", code)
	}
}
