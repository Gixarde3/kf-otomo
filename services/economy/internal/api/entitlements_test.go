package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// fakeEntitlements answers with whatever the test set, and records what it was asked.
type fakeEntitlements struct {
	row    entitlement.Entitlement
	rows   []entitlement.Entitlement
	result entitlement.ClaimResult
	err    error

	gotCreate  entitlement.CreateRequest
	gotPlayer  uuid.UUID
	gotID      uuid.UUID
	gotInclude bool
	calls      int
}

func (f *fakeEntitlements) Create(_ context.Context, req entitlement.CreateRequest) (entitlement.Entitlement, error) {
	f.calls++
	f.gotCreate = req
	return f.row, f.err
}

func (f *fakeEntitlements) List(_ context.Context, player uuid.UUID, includeClaimed bool) ([]entitlement.Entitlement, error) {
	f.calls++
	f.gotPlayer, f.gotInclude = player, includeClaimed
	return f.rows, f.err
}

func (f *fakeEntitlements) Claim(_ context.Context, id, player uuid.UUID) (entitlement.ClaimResult, error) {
	f.calls++
	f.gotID, f.gotPlayer = id, player
	return f.result, f.err
}

// serveRoute runs one request through a route's own pattern, so a path parameter is filled in by
// the mux the server actually uses rather than by the test. It also proves the pattern is one
// net/http accepts — a bad one panics here rather than at start-up.
func serveRoute(t *testing.T, pattern string, h http.HandlerFunc, method, target, body string, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(pattern, h)
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// claimPattern is the entitlement claim route, taken from the table rather than retyped, so a test
// cannot pass against a path the service does not serve. The match is on the whole path because the
// player tasks ladder ends in /claim too, and a suffix match would hand this test the tasks route.
func claimPattern(t *testing.T) Route {
	t.Helper()
	for _, rt := range Routes() {
		if rt.Path == InternalPrefix+"/entitlements/{id}/claim" {
			return rt
		}
	}
	t.Fatal("the route table has no claim route")
	return Route{}
}

// TestCreateEntitlementRefusesAnAmount is decision T2 at the wire, in the same shape the grant
// route enforces it: a caller names a reward class and never a number, and a body that tries to
// choose the number is refused instead of being paid something else.
func TestCreateEntitlementRefusesAnAmount(t *testing.T) {
	f := &fakeEntitlements{}
	rec := serveRoute(t, http.MethodPost+" "+InternalPrefix+"/entitlements", CreateEntitlement(Deps{Entitlements: f}),
		http.MethodPost, InternalPrefix+"/entitlements",
		`{"player_id":"`+playerID.String()+`","kind":"daily.box","rule":"match.default","amount":500000}`, nil)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code != "invalid_body" {
		t.Errorf("code = %q, want invalid_body", code)
	}
	if f.calls != 0 {
		t.Errorf("the store was called %d times for a body it must refuse", f.calls)
	}
}

// TestCreateEntitlementMapsRefusals: each sentinel has one status and one code, because a caller
// acts on the code (a typo to fix, a cap to wait out) and not on the prose.
func TestCreateEntitlementMapsRefusals(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{entitlement.ErrKindUnknown, http.StatusUnprocessableEntity, "kind_unknown"},
		{entitlement.ErrClassUnknown, http.StatusUnprocessableEntity, "class_unknown"},
		{entitlement.ErrCap, http.StatusConflict, "entitlement_cap"},
		{entitlement.ErrKeyReused, http.StatusConflict, "idempotency_key_reused"},
		{entitlement.ErrInvalidRequest, http.StatusBadRequest, "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			f := &fakeEntitlements{err: tc.err}
			rec := serveRoute(t, http.MethodPost+" "+InternalPrefix+"/entitlements", CreateEntitlement(Deps{Entitlements: f}),
				http.MethodPost, InternalPrefix+"/entitlements",
				`{"player_id":"`+playerID.String()+`","kind":"daily.box","rule":"match.default"}`, nil)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if code := errorCode(t, rec); code != tc.code {
				t.Errorf("code = %q, want %q", code, tc.code)
			}
		})
	}
}

// TestCreateEntitlementPassesTheBodyThrough: what the route hands the store is what the body said,
// including meta as the caller's own bytes and the zero available_at that means "claimable now".
func TestCreateEntitlementPassesTheBodyThrough(t *testing.T) {
	f := &fakeEntitlements{}
	rec := serveRoute(t, http.MethodPost+" "+InternalPrefix+"/entitlements", CreateEntitlement(Deps{Entitlements: f}),
		http.MethodPost, InternalPrefix+"/entitlements",
		`{"player_id":"`+playerID.String()+`","kind":"daily.box","rule":"match.default","source":"event-9","meta":{"a":{"b":1}},"key":"k-1"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	got := f.gotCreate
	if got.PlayerID != playerID || got.Kind != "daily.box" || got.Rule != "match.default" || got.Source != "event-9" || got.Key != "k-1" {
		t.Errorf("store got %+v, want the body's player, kind, rule, source and key", got)
	}
	if string(got.Meta) != `{"a":{"b":1}}` {
		t.Errorf("meta = %s, want the caller's bytes untouched", got.Meta)
	}
	if !got.AvailableAt.IsZero() {
		t.Errorf("available_at = %v, want the zero time (claimable now) when the body omits it", got.AvailableAt)
	}
}

// TestCreateEntitlementParsesAvailableAt: the one field with a format. A bad timestamp is refused
// here rather than being defaulted to "now", which would make a crate opens immediately because of
// a typo.
func TestCreateEntitlementParsesAvailableAt(t *testing.T) {
	f := &fakeEntitlements{}
	body := `{"player_id":"` + playerID.String() + `","kind":"daily.box","rule":"match.default","available_at":"2026-05-01T10:00:00Z"}`
	if rec := serveRoute(t, http.MethodPost+" "+InternalPrefix+"/entitlements", CreateEntitlement(Deps{Entitlements: f}),
		http.MethodPost, InternalPrefix+"/entitlements", body, nil); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got, want := f.gotCreate.AvailableAt, time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("available_at = %v, want %v", got, want)
	}

	bad := `{"player_id":"` + playerID.String() + `","kind":"daily.box","rule":"match.default","available_at":"tomorrow"}`
	rec := serveRoute(t, http.MethodPost+" "+InternalPrefix+"/entitlements", CreateEntitlement(Deps{Entitlements: f}),
		http.MethodPost, InternalPrefix+"/entitlements", bad, nil)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_body" {
		t.Errorf("bad available_at: status %d code %q, want 400 invalid_body", rec.Code, errorCode(t, rec))
	}
}

// TestClaimEntitlementUsesThePathID: the id comes from the path and the player from the body, and
// the answer carries the three fields a caller renders — applied, balances and an items list that
// is present even when nothing but money was paid.
func TestClaimEntitlementUsesThePathID(t *testing.T) {
	id := uuid.New()
	f := &fakeEntitlements{result: entitlement.ClaimResult{
		Applied:  true,
		Balances: []ledger.Balance{{Currency: "coin", Balance: 100}},
		Items:    []ledger.ItemMove{},
	}}
	rt := claimPattern(t)
	target := strings.Replace(rt.Path, "{id}", id.String(), 1)
	rec := serveRoute(t, rt.Pattern(), ClaimEntitlement(Deps{Entitlements: f}),
		http.MethodPost, target, `{"player_id":"`+playerID.String()+`","key":"claim-1"}`, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if f.gotID != id {
		t.Errorf("claimed %s, want the path's %s", f.gotID, id)
	}
	if f.gotPlayer != playerID {
		t.Errorf("claimed for %s, want the body's %s", f.gotPlayer, playerID)
	}

	var body struct {
		Applied  bool             `json:"applied"`
		Balances []ledger.Balance `json:"balances"`
		Items    []any            `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Applied || len(body.Balances) != 1 || body.Balances[0].Balance != 100 {
		t.Errorf("body = %s, want applied with one coin balance of 100", rec.Body.String())
	}
	if body.Items == nil {
		t.Error(`the answer has no "items" array; a client would need a second branch for that`)
	}
}

// TestClaimEntitlementMapsItsRefusals: the three ways a claim is refused, each with the code that
// tells the caller whether to wait, give up or fix the request.
func TestClaimEntitlementMapsItsRefusals(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{entitlement.ErrNotReady, http.StatusConflict, "entitlement_not_ready"},
		{entitlement.ErrClaimed, http.StatusConflict, "entitlement_claimed"},
		{entitlement.ErrNotFound, http.StatusNotFound, "entitlement_not_found"},
		{entitlement.ErrClassUnknown, http.StatusUnprocessableEntity, "class_unknown"},
	}
	rt := claimPattern(t)
	target := strings.Replace(rt.Path, "{id}", uuid.New().String(), 1)
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			f := &fakeEntitlements{err: tc.err}
			rec := serveRoute(t, rt.Pattern(), ClaimEntitlement(Deps{Entitlements: f}),
				http.MethodPost, target, `{"player_id":"`+playerID.String()+`","key":"claim-1"}`, nil)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if code := errorCode(t, rec); code != tc.code {
				t.Errorf("code = %q, want %q", code, tc.code)
			}
		})
	}
}

// TestClaimRefusesAMalformedRequest: an id that is not a UUID, a player that is not one, and a key
// that is not a key are all refused before the store is asked, so a typo costs one round trip
// rather than a 404 the caller has to interpret.
func TestClaimRefusesAMalformedRequest(t *testing.T) {
	rt := claimPattern(t)
	cases := []struct{ name, target, body string }{
		{"bad id", strings.Replace(rt.Path, "{id}", "not-a-uuid", 1), `{"player_id":"` + playerID.String() + `","key":"k"}`},
		{"bad player", strings.Replace(rt.Path, "{id}", uuid.New().String(), 1), `{"player_id":"nope","key":"k"}`},
		{"no key", strings.Replace(rt.Path, "{id}", uuid.New().String(), 1), `{"player_id":"` + playerID.String() + `"}`},
		{"space in key", strings.Replace(rt.Path, "{id}", uuid.New().String(), 1), `{"player_id":"` + playerID.String() + `","key":"no spaces"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeEntitlements{}
			rec := serveRoute(t, rt.Pattern(), ClaimEntitlement(Deps{Entitlements: f}), http.MethodPost, tc.target, tc.body, nil)
			if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_body" {
				t.Errorf("status %d code %q, want 400 invalid_body", rec.Code, errorCode(t, rec))
			}
			if f.calls != 0 {
				t.Error("the store was asked about a malformed request")
			}
		})
	}
}

// TestPlayerEntitlementsUsesTheTokenSubject: the player's own list, keyed by the token and never by
// the request, and never widened to claimed rows — those are history, not rewards owed.
func TestPlayerEntitlementsUsesTheTokenSubject(t *testing.T) {
	f := &fakeEntitlements{rows: []entitlement.Entitlement{{ID: uuid.New(), PlayerID: playerID, Kind: "daily.box"}}}
	ctx := auth.WithIdentity(t.Context(), &auth.Identity{Subject: playerID})
	rec := serveRoute(t, http.MethodGet+" "+PlayerPrefix+"/entitlements", PlayerEntitlements(Deps{Entitlements: f}),
		http.MethodGet, PlayerPrefix+"/entitlements", "", ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if f.gotPlayer != playerID {
		t.Errorf("listed %s, want the token's subject %s", f.gotPlayer, playerID)
	}
	if f.gotInclude {
		t.Error("the player's own list asked for claimed rows")
	}
	var body entitlementsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.PlayerID != playerID || len(body.Entitlements) != 1 {
		t.Errorf("body = %+v, want the player's one row", body)
	}
}

// TestInternalEntitlementsReadsTheQuery: the internal read takes a player_id and an optional
// include_claimed, and an unparseable flag is a client error rather than a silent false — a caller
// that asked for claimed rows and got none would believe a claim had been lost.
func TestInternalEntitlementsReadsTheQuery(t *testing.T) {
	f := &fakeEntitlements{}
	rec := serveRoute(t, http.MethodGet+" "+InternalPrefix+"/entitlements", InternalEntitlements(Deps{Entitlements: f}),
		http.MethodGet, InternalPrefix+"/entitlements?player_id="+playerID.String()+"&include_claimed=true", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if f.gotPlayer != playerID || !f.gotInclude {
		t.Errorf("got player %s include %v, want %s and true", f.gotPlayer, f.gotInclude, playerID)
	}

	rec = serveRoute(t, http.MethodGet+" "+InternalPrefix+"/entitlements", InternalEntitlements(Deps{Entitlements: f}),
		http.MethodGet, InternalPrefix+"/entitlements?player_id="+playerID.String(), "", nil)
	if rec.Code != http.StatusOK || f.gotInclude {
		t.Errorf("default read: status %d include %v, want 200 and false", rec.Code, f.gotInclude)
	}

	rec = serveRoute(t, http.MethodGet+" "+InternalPrefix+"/entitlements", InternalEntitlements(Deps{Entitlements: f}),
		http.MethodGet, InternalPrefix+"/entitlements?player_id="+playerID.String()+"&include_claimed=sometimes", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad include_claimed: status = %d, want 400", rec.Code)
	}

	rec = serveRoute(t, http.MethodGet+" "+InternalPrefix+"/entitlements", InternalEntitlements(Deps{Entitlements: f}),
		http.MethodGet, InternalPrefix+"/entitlements", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("missing player_id: status = %d, want 400", rec.Code)
	}
}
