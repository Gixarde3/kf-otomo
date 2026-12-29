package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

type fakeEarly struct {
	res   entitlement.EarlyClaimResult
	price entitlement.EarlyPrice
	err   error
	got   entitlement.EarlyClaimRequest
	calls int
}

func (f *fakeEarly) ClaimEarly(_ context.Context, r entitlement.EarlyClaimRequest) (entitlement.EarlyClaimResult, error) {
	f.calls++
	f.got = r
	return f.res, f.err
}
func (f *fakeEarly) EarlyPrice(_ context.Context, _, _ uuid.UUID) (entitlement.EarlyPrice, error) {
	return f.price, f.err
}

func (f *fakeEarly) PriceOf(entitlement.Entitlement) (*entitlement.EarlyPrice, error) {
	return nil, f.err
}

func TestClaimWithEarlyGoesToTheEarlyPathAndReportsTheCharge(t *testing.T) {
	plain := &fakeEntitlements{}
	early := &fakeEarly{res: entitlement.EarlyClaimResult{Early: true, Charged: []entitlement.Cost{{Currency: "coin", Amount: 80}}}}
	id := uuid.New()
	rt := claimPattern(t)
	rec := serveRoute(t, rt.Pattern(), ClaimEntitlement(Deps{Entitlements: plain, EarlyClaims: early}), http.MethodPost,
		InternalPrefix+"/entitlements/"+id.String()+"/claim",
		`{"player_id":"`+playerID.String()+`","key":"k-1","early":true}`, nil)
	if rec.Code != http.StatusOK || plain.calls != 0 || early.calls != 1 {
		t.Fatalf("status %d plain=%d early=%d: %s", rec.Code, plain.calls, early.calls, rec.Body.String())
	}
	if early.got.ID != id || early.got.PlayerID != playerID || early.got.Key != "k-1" {
		t.Errorf("early got %+v", early.got)
	}
	if body := rec.Body.String(); !contains(body, `"charged":[{"currency":"coin","amount":80}]`) || !contains(body, `"early":true`) {
		t.Errorf("answer does not report the charge: %s", body)
	}

	// Without the flag the plain path runs, as before.
	plain, early = &fakeEntitlements{}, &fakeEarly{}
	rec = serveRoute(t, rt.Pattern(), ClaimEntitlement(Deps{Entitlements: plain, EarlyClaims: early}), http.MethodPost,
		InternalPrefix+"/entitlements/"+id.String()+"/claim", `{"player_id":"`+playerID.String()+`","key":"k-1"}`, nil)
	if rec.Code != http.StatusOK || plain.calls != 1 || early.calls != 0 {
		t.Fatalf("plain claim: status %d plain=%d early=%d", rec.Code, plain.calls, early.calls)
	}
}

func TestEarlyClaimRefusalsKeepTheLedgersCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{ledger.ErrInsufficientFunds, http.StatusConflict, "insufficient_funds"},
		{entitlement.ErrNotReady, http.StatusConflict, "entitlement_not_ready"},
		{entitlement.ErrClaimed, http.StatusConflict, "entitlement_claimed"},
		{ledger.ErrIdempotencyReuse, http.StatusConflict, "idempotency_key_reused"},
		{entitlement.ErrEarlyNotOffered, http.StatusNotFound, "early_claim_not_offered"},
	} {
		early := &fakeEarly{err: tc.err}
		rec := serveRoute(t, claimPattern(t).Pattern(), ClaimEntitlement(Deps{Entitlements: &fakeEntitlements{}, EarlyClaims: early}),
			http.MethodPost, InternalPrefix+"/entitlements/"+uuid.New().String()+"/claim",
			`{"player_id":"`+playerID.String()+`","key":"k","early":true}`, nil)
		if rec.Code != tc.status || errorCode(t, rec) != tc.code {
			t.Errorf("%v: got %d %q, want %d %q", tc.err, rec.Code, errorCode(t, rec), tc.status, tc.code)
		}
	}
}

func TestEarlyClaimPriceRoute(t *testing.T) {
	var rt Route
	for _, r := range Routes() {
		if r.Path == InternalPrefix+"/entitlements/{id}/early_claim" {
			rt = r
		}
	}
	if rt.Method != http.MethodGet || len(rt.Roles) != 1 || rt.Roles[0] != "gameserver" {
		t.Fatalf("route = %+v, want GET for the game server only", rt)
	}
	at := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	f := &fakeEarly{price: entitlement.EarlyPrice{Cost: []entitlement.Cost{{Currency: "gold", Amount: 40}}, AvailableAt: at}}
	h := EntitlementEarlyClaim(Deps{EarlyClaims: f})
	id := uuid.New()
	rec := serveRoute(t, rt.Pattern(), h, http.MethodGet, InternalPrefix+"/entitlements/"+id.String()+"/early_claim?player_id="+playerID.String(), "", nil)
	if rec.Code != http.StatusOK || !contains(rec.Body.String(), `"cost":[{"currency":"gold","amount":40}]`) || !contains(rec.Body.String(), `"available_at":"2026-11-05T10:00:00Z"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec = serveRoute(t, rt.Pattern(), h, http.MethodGet, InternalPrefix+"/entitlements/"+id.String()+"/early_claim", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("no player_id: %d", rec.Code)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
