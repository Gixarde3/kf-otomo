package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// TestSpendCapRefusalsMapToTheirCodes: the two refusals the minors' caps add reach the client as
// 403 minor_spend_limit and 503 age_state_unavailable.
func TestSpendCapRefusalsMapToTheirCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{ledger.ErrMinorSpendLimit, http.StatusForbidden, "minor_spend_limit"},
		{ledger.ErrAgeStateUnavailable, http.StatusServiceUnavailable, "age_state_unavailable"},
	} {
		for name, refuse := range map[string]func(Deps, http.ResponseWriter, *http.Request, error){
			"ledger": Deps.refuse, "entitlement": Deps.refuseEntitlement,
		} {
			rec := httptest.NewRecorder()
			refuse(Deps{}, rec, httptest.NewRequest(http.MethodPost, "/", nil), errors.Join(tc.err))
			var body struct {
				Error struct{ Code string } `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != tc.status || body.Error.Code != tc.code {
				t.Errorf("%s %v = %d %q, want %d %q", name, tc.err, rec.Code, body.Error.Code, tc.status, tc.code)
			}
		}
	}
}
