package api

import (
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
)

// TestCreateEntitlementMapsTheGuardRefusals: one status and one code per guard sentinel.
func TestCreateEntitlementMapsTheGuardRefusals(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{entitlement.ErrClassNotAllowed, http.StatusUnprocessableEntity, "class_not_allowed"},
		{entitlement.ErrOutOfRange, http.StatusUnprocessableEntity, "available_at_out_of_range"},
		{entitlement.ErrMintLimited, http.StatusTooManyRequests, "mint_limited"},
		{entitlement.ErrPlayerNotFound, http.StatusNotFound, "player_not_found"},
		{entitlement.ErrPlayersUnavailable, http.StatusServiceUnavailable, "identity_unavailable"},
		// max_open keeps the code and status it has always had.
		{entitlement.ErrCap, http.StatusConflict, "entitlement_cap"},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			f := &fakeEntitlements{err: tc.err}
			rec := serveRoute(t, http.MethodPost+" "+InternalPrefix+"/entitlements", CreateEntitlement(Deps{Entitlements: f}),
				http.MethodPost, InternalPrefix+"/entitlements",
				`{"player_id":"`+playerID.String()+`","kind":"daily.box","rule":"match.default"}`, nil)
			if rec.Code != tc.status || errorCode(t, rec) != tc.code {
				t.Fatalf("got %d %q, want %d %q: %s", rec.Code, errorCode(t, rec), tc.status, tc.code, rec.Body.String())
			}
		})
	}
}
