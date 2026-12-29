package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

var (
	playerID = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789ab")
	matchID  = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789cd")
)

// fakeLedger answers with whatever the test set, and records the last request.
type fakeLedger struct {
	result  ledger.Result
	err     error
	wallet  []ledger.Balance
	got     ledger.GrantRequest
	calls   int
	gotUser uuid.UUID

	items    []store.ItemOwned
	pity     map[string]int64
	tracks   []ledger.TrackState
	history  []store.LedgerRow
	gotLimit int

	purchase    ledger.PurchaseResult
	roll        ledger.RollResult
	claim       ledger.ClaimResult
	consume     ledger.ConsumeResult
	progress    ledger.ProgressResult
	gauge       ledger.GaugeResult
	fact        ledger.FactResult
	attrs       ledger.AttrsResult
	advance     ledger.AdvanceResult
	gotPurchase ledger.PurchaseRequest
	gotRoll     ledger.RollRequest
	gotClaim    ledger.ClaimRequest
	gotReport   ledger.MatchReportRequest
	report      ledger.MatchReportResult
	gotConsume  ledger.ConsumeRequest
	gotProgress ledger.ProgressRequest
	gotGauge    ledger.GaugeRequest
	gotFact     ledger.FactRequest
	gotAttrs    ledger.AttrsRequest
	gotAdvance  ledger.AdvanceRequest
}

func (f *fakeLedger) Grant(_ context.Context, req ledger.GrantRequest) (ledger.Result, error) {
	f.calls++
	f.got = req
	return f.result, f.err
}

func (f *fakeLedger) Wallet(_ context.Context, player uuid.UUID) ([]ledger.Balance, error) {
	f.gotUser = player
	return f.wallet, nil
}

// The rest of the Ledger port. Each answers what the test set, so a handler test can describe an
// outcome without a database; the behaviour behind them is proved in internal/store.

func (f *fakeLedger) Inventory(_ context.Context, player uuid.UUID) ([]store.ItemOwned, error) {
	f.gotUser = player
	return f.items, f.err
}

func (f *fakeLedger) Purchase(_ context.Context, req ledger.PurchaseRequest) (ledger.PurchaseResult, error) {
	f.calls++
	f.gotPurchase = req
	return f.purchase, f.err
}

func (f *fakeLedger) Roll(_ context.Context, req ledger.RollRequest) (ledger.RollResult, error) {
	f.calls++
	f.gotRoll = req
	return f.roll, f.err
}

func (f *fakeLedger) PityFor(_ context.Context, player uuid.UUID) (map[string]int64, error) {
	f.gotUser = player
	return f.pity, f.err
}

func (f *fakeLedger) Tasks(_ context.Context, player uuid.UUID) ([]ledger.TrackState, error) {
	f.gotUser = player
	return f.tracks, f.err
}

func (f *fakeLedger) Claim(_ context.Context, req ledger.ClaimRequest) (ledger.ClaimResult, error) {
	f.calls++
	f.gotClaim = req
	return f.claim, f.err
}

func (f *fakeLedger) Consume(_ context.Context, req ledger.ConsumeRequest) (ledger.ConsumeResult, error) {
	f.calls++
	f.gotConsume = req
	return f.consume, f.err
}

func (f *fakeLedger) SetAttrs(_ context.Context, req ledger.AttrsRequest) (ledger.AttrsResult, error) {
	f.calls++
	f.gotAttrs = req
	return f.attrs, f.err
}

func (f *fakeLedger) AdvanceAttr(_ context.Context, req ledger.AdvanceRequest) (ledger.AdvanceResult, error) {
	f.calls++
	f.gotAdvance = req
	return f.advance, f.err
}

func (f *fakeLedger) ReportProgress(_ context.Context, req ledger.ProgressRequest) (ledger.ProgressResult, error) {
	f.calls++
	f.gotProgress = req
	return f.progress, f.err
}

func (f *fakeLedger) SetGauge(_ context.Context, req ledger.GaugeRequest) (ledger.GaugeResult, error) {
	f.calls++
	f.gotGauge = req
	return f.gauge, f.err
}

func (f *fakeLedger) ReportFact(_ context.Context, req ledger.FactRequest) (ledger.FactResult, error) {
	f.calls++
	f.gotFact = req
	return f.fact, f.err
}

func (f *fakeLedger) History(_ context.Context, player uuid.UUID, limit int) ([]store.LedgerRow, error) {
	f.gotUser = player
	f.gotLimit = limit
	return f.history, f.err
}

// serve runs one request against a handler.
func serve(t *testing.T, h http.HandlerFunc, body string, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(http.MethodGet, "/", nil)
	} else {
		req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	}
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// errorCode reads the COM-5 code out of a response.
func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}

// TestGrantsRefusesANumber is decision T2 at the wire: the route takes a class, and a body that
// tries to name an amount is refused rather than paid something else. DisallowUnknownFields is
// what makes that a 400 instead of a silently ignored field.
func TestGrantsRefusesANumber(t *testing.T) {
	f := &fakeLedger{}
	rec := serve(t, Grants(Deps{Ledger: f}), `{"player_id":"`+playerID.String()+`","key":"k","reason":"r","class":"match.default","amount":500000}`+"\n", nil)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if code := errorCode(t, rec); code != "invalid_body" {
		t.Errorf("code = %q, want invalid_body", code)
	}
	if f.calls != 0 {
		t.Error("the ledger was called for a body it should have refused")
	}
}

// TestGrantsMapsLedgerErrors: the ledger's sentinels become the documented statuses, and the
// failure a caller acts on differently has a different code.
func TestGrantsMapsLedgerErrors(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{ledger.ErrUnknownRewardClass, http.StatusUnprocessableEntity, "unknown_reward_class"},
		{ledger.ErrUnknownCurrency, http.StatusUnprocessableEntity, "unknown_currency"},
		{ledger.ErrBudgetExceeded, http.StatusConflict, "budget_exceeded"},
		{ledger.ErrInsufficientFunds, http.StatusConflict, "insufficient_funds"},
		{ledger.ErrIdempotencyReuse, http.StatusConflict, "idempotency_key_reused"},
		{ledger.ErrMatchNotObserved, http.StatusConflict, "match_not_observed"},
		{ledger.ErrInvalidRequest, http.StatusBadRequest, "invalid_request"},
	}
	for _, tc := range cases {
		rec := serve(t, Grants(Deps{Ledger: &fakeLedger{err: tc.err}}),
			`{"player_id":"`+playerID.String()+`","key":"k","reason":"r","class":"match.default"}`+"\n", nil)
		if rec.Code != tc.status {
			t.Errorf("%v: status = %d, want %d", tc.err, rec.Code, tc.status)
		}
		if code := errorCode(t, rec); code != tc.code {
			t.Errorf("%v: code = %q, want %q", tc.err, code, tc.code)
		}
	}
}

// TestLootKeysTheRewardByMatchID is decision T2: the idempotency key of a match reward is the
// match id, whatever the caller sent, so a retried callback cannot pay twice.
func TestLootKeysTheRewardByMatchID(t *testing.T) {
	f := &fakeLedger{result: ledger.Result{Balances: []ledger.Balance{{Currency: "coin", Balance: 100}}}}
	rec := serve(t, Loot(Deps{Ledger: f}),
		`{"player_id":"`+playerID.String()+`","match_id":"`+matchID.String()+`","class":"match.default"}`+"\n", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if f.got.Op != ledger.OpLoot {
		t.Errorf("op = %q, want %q", f.got.Op, ledger.OpLoot)
	}
	if f.got.Key != matchID.String() {
		t.Errorf("key = %q, want the match id %q", f.got.Key, matchID)
	}
	if f.got.MatchID != matchID {
		t.Errorf("match id = %s, want %s", f.got.MatchID, matchID)
	}
	if f.got.Reason == "" {
		t.Error("the reward carried no reason")
	}
	if !strings.Contains(rec.Body.String(), `"replayed":false`) {
		t.Errorf("body = %s, want a replayed flag", rec.Body.String())
	}
}

// TestLootRefusesAKeyField: the loot body has no key, because the match id is the key.
func TestLootRefusesAKeyField(t *testing.T) {
	rec := serve(t, Loot(Deps{Ledger: &fakeLedger{}}),
		`{"player_id":"`+playerID.String()+`","match_id":"`+matchID.String()+`","class":"match.default","key":"mine"}`+"\n", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// TestLootRefusesAMalformedMatchID keeps a bad uuid out of the claim lookup.
func TestLootRefusesAMalformedMatchID(t *testing.T) {
	rec := serve(t, Loot(Deps{Ledger: &fakeLedger{}}),
		`{"player_id":"`+playerID.String()+`","match_id":"not-a-uuid","class":"match.default"}`+"\n", nil)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_body" {
		t.Fatalf("status = %d code = %s, want 400 invalid_body", rec.Code, errorCode(t, rec))
	}
}

// TestPlayerWalletUsesTheTokenSubject: the player id comes from the verified token and never from
// the request, so there is no parameter to tamper with.
func TestPlayerWalletUsesTheTokenSubject(t *testing.T) {
	f := &fakeLedger{wallet: []ledger.Balance{{Currency: "coin", Balance: 100}}}
	ctx := auth.WithIdentity(t.Context(), &auth.Identity{Subject: playerID})
	rec := serve(t, PlayerWallet(Deps{Ledger: f}), "", ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if f.gotUser != playerID {
		t.Errorf("queried %s, want the token's subject %s", f.gotUser, playerID)
	}
	var body walletResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.PlayerID != playerID || len(body.Balances) != 1 || body.Balances[0].Balance != 100 {
		t.Errorf("body = %+v, want the player's one coin balance", body)
	}
}

// TestEveryRouteHasAHandler: the route table and the handler table are two lists, and a route
// added to one without the other would be a start-up failure in server.Run. This test is the
// cheaper place to find out.
func TestEveryRouteHasAHandler(t *testing.T) {
	handlers := Handlers(Deps{Ledger: &fakeLedger{}})
	for _, rt := range Routes() {
		if handlers[rt.Pattern()] == nil {
			t.Errorf("route %q has no handler", rt.Pattern())
		}
	}
	if len(handlers) != len(Routes()) {
		t.Errorf("%d handlers for %d routes", len(handlers), len(Routes()))
	}
}

func (f *fakeLedger) ReportMatch(_ context.Context, req ledger.MatchReportRequest) (ledger.MatchReportResult, error) {
	f.calls++
	f.gotReport = req
	return f.report, f.err
}
