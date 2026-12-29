package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

func rollCtx() context.Context {
	return auth.WithIdentity(context.Background(), &auth.Identity{Subject: playerID})
}

func TestRollBodyNamesThePoolByIDXorPayment(t *testing.T) {
	pay := `[{"item":"frag","amount":2},{"currency":"ticket","amount":1}]`
	bad := map[string]string{
		"both":                  `{"pool_id":"p","payment":` + pay + `}`,
		"neither":               `{"count":1}`,
		"empty payment":         `{"payment":[]}`,
		"empty payment and id":  `{"pool_id":"p","payment":[]}`,
		"payment with count 2":  `{"payment":` + pay + `,"count":2}`,
		"payment with count 10": `{"payment":` + pay + `,"count":10}`,
		"payment with negative": `{"payment":` + pay + `,"count":-1}`,
	}
	for name, body := range bad {
		f := &fakeLedger{}
		rec := serve(t, PlayerRoll(Deps{Ledger: f}), body, rollCtx())
		if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_request" || f.calls != 0 {
			t.Errorf("%s: %d %q calls=%d, want 400 invalid_request and no roll", name, rec.Code, errorCode(t, rec), f.calls)
		}
	}

	for name, body := range map[string]string{
		"payment, count absent": `{"payment":` + pay + `}`,
		"payment, count 1":      `{"payment":` + pay + `,"count":1}`,
	} {
		f := &fakeLedger{roll: ledger.RollResult{PoolID: "mixed"}}
		rec := serve(t, PlayerRoll(Deps{Ledger: f}), body, rollCtx())
		if rec.Code != http.StatusOK || f.calls != 1 {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		got := f.gotRoll
		if got.PoolID != "" || got.Count != 1 || len(got.Payment) != 2 ||
			got.Payment[0] != (ledger.PaymentEntry{Item: "frag", Amount: 2}) ||
			got.Payment[1] != (ledger.PaymentEntry{Currency: "ticket", Amount: 1}) {
			t.Errorf("%s: request = %+v", name, got)
		}
		if !contains(rec.Body.String(), `"pool_id":"mixed"`) {
			t.Errorf("%s: the answer does not name the rolled pool: %s", name, rec.Body.String())
		}
	}

	// By id is unchanged, count and all.
	f := &fakeLedger{}
	if rec := serve(t, PlayerRoll(Deps{Ledger: f}), `{"pool_id":"p","count":10}`, rollCtx()); rec.Code != http.StatusOK ||
		f.gotRoll.PoolID != "p" || f.gotRoll.Count != 10 || f.gotRoll.Payment != nil {
		t.Errorf("by id: %d %+v", rec.Code, f.gotRoll)
	}
}

func TestRollRefusalCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{ledger.ErrNoMatch, http.StatusUnprocessableEntity, "no_match"},
		{ledger.ErrInsufficientItems, http.StatusConflict, "insufficient_items"},
		{ledger.ErrInsufficientFunds, http.StatusConflict, "insufficient_funds"},
	} {
		f := &fakeLedger{err: tc.err}
		rec := serve(t, PlayerRoll(Deps{Ledger: f}), `{"payment":[{"currency":"ticket","amount":1}]}`, rollCtx())
		if rec.Code != tc.status || errorCode(t, rec) != tc.code {
			t.Errorf("%v: %d %q, want %d %q", tc.err, rec.Code, errorCode(t, rec), tc.status, tc.code)
		}
	}
}
