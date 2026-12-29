// GET /internal/auth/accounts/{account_id}/identities: a player's linked accounts for the
// staff player page (design/21 §9). Session serves that page and owns no copy of
// Auth's tables, so it asks here with auth_session.key on Auth's internal listener.
//
// The answer is the player route's view, field for field: the method, when it was linked,
// when it was last used, and the safe display hint. Never an external_id that is a hash, a
// credential or a token. An account that does not exist, erased or never created, is an
// empty list rather than a 404, so the answer says nothing a caller could not see on the
// player page.

package api

import (
	"context"
	"log/slog"
	"net/http"
	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// IdentityLister is the one store call the internal read makes. *store.DB satisfies it.
type IdentityLister interface {
	ListIdentities(ctx context.Context, accountID string) ([]store.Identity, error)
}

type accountIdentitiesResponse struct {
	SchemaVersion int            `json:"schema_version"`
	AccountID     string         `json:"account_id"`
	Identities    []identityView `json:"identities"`
}

// AccountIdentities returns the GET /internal/auth/accounts/{account_id}/identities handler.
// The service-key check is the caller's (servicekey.Keys.Require), so this handler only
// reads.
func AccountIdentities(s IdentityLister, logger *slog.Logger) http.HandlerFunc {
	log := loggerOr(logger)
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("account_id"))
		if err != nil {
			writeValidationFailed(w, r, "account_id must be a UUID")
			return
		}
		list, err := s.ListIdentities(r.Context(), id.String())
		if err != nil {
			internalError(w, r, log, "list identities for staff", err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, accountIdentitiesResponse{
			SchemaVersion: schemaVersion, AccountID: id.String(), Identities: identityViews(list),
		})
	}
}
