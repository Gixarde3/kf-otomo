// GET and DELETE /internal/auth/subjects/{player_id}: export and erase one player's data
// in Auth, for Session's privacy orchestrator (design/41). Admitted with auth_session.key
// on Auth's internal listener, like the linked-accounts read.
//
// The export holds the account, its ways to sign in (method, when linked and last used,
// the safe display hint), its sessions (refresh families, never a token or a hash) and its
// sign-in events (time, method, outcome; the address and User-Agent hashes are withheld).
// The erasure is the account erasure of DELETE /auth/account plus the account's earlier
// sign-in events, in one transaction, and it is idempotent.

package api

import (
	"context"
	"log/slog"
	"net/http"
	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// SubjectStore is the store calls behind the subject routes. *store.DB satisfies it.
type SubjectStore interface {
	ExportSubject(ctx context.Context, accountID string) (store.SubjectExport, error)
	EraseSubject(ctx context.Context, accountID string, accountHash []byte, ev store.LoginEvent) ([]store.SubjectAction, error)
}

// subjectWithheld names what the export deliberately leaves out.
var subjectWithheld = []string{
	"identity_binding.external_id",
	"refresh_token.token_hash",
	"auth_login_event.ip_hash",
	"auth_login_event.ua_hash",
}

type subjectExportResponse struct {
	SchemaVersion int             `json:"schema_version"`
	Service       string          `json:"service"`
	PlayerID      string          `json:"player_id"`
	Data          subjectData     `json:"data"`
	Withheld      []string        `json:"withheld"`
	Truncated     map[string]bool `json:"truncated,omitempty"`
}

type subjectData struct {
	Account      []store.SubjectAccount `json:"account"`
	Identities   []identityView         `json:"identities"`
	Sessions     []store.SubjectFamily  `json:"sessions"`
	SignInEvents []store.SubjectEvent   `json:"sign_in_events"`
}

type subjectEraseResponse struct {
	SchemaVersion int                   `json:"schema_version"`
	Service       string                `json:"service"`
	PlayerID      string                `json:"player_id"`
	Actions       []store.SubjectAction `json:"actions"`
}

const subjectService = "auth"

// SubjectExport returns the GET /internal/auth/subjects/{player_id} handler.
func SubjectExport(s SubjectStore, logger *slog.Logger) http.HandlerFunc {
	log := loggerOr(logger)
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("player_id"))
		if err != nil {
			writeValidationFailed(w, r, "player_id must be a UUID")
			return
		}
		ex, err := s.ExportSubject(r.Context(), id.String())
		if err != nil {
			internalError(w, r, log, "export subject", err)
			return
		}
		data := subjectData{
			Account:      []store.SubjectAccount{},
			Identities:   identityViews(ex.Identities),
			Sessions:     ex.Families,
			SignInEvents: ex.Events,
		}
		if ex.Account != nil {
			data.Account = append(data.Account, *ex.Account)
		}
		resp := subjectExportResponse{
			SchemaVersion: schemaVersion, Service: subjectService, PlayerID: id.String(),
			Data: data, Withheld: subjectWithheld,
		}
		if len(ex.Truncated) > 0 {
			resp.Truncated = ex.Truncated
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, resp)
	}
}

// SubjectErase returns the DELETE /internal/auth/subjects/{player_id} handler. The
// tombstone is keyed with the pepper exactly as DELETE /auth/account keys it.
func SubjectErase(s SubjectStore, pep *pepper.Pepper, logger *slog.Logger) http.HandlerFunc {
	log := loggerOr(logger)
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("player_id"))
		if err != nil {
			writeValidationFailed(w, r, "player_id must be a UUID")
			return
		}
		ev := store.LoginEvent{RequestID: RequestID(r.Context())}
		actions, err := s.EraseSubject(r.Context(), id.String(), pep.Derive(pepper.NamespaceAccount, id.String()), ev)
		if err != nil {
			internalError(w, r, log, "erase subject", err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, subjectEraseResponse{
			SchemaVersion: schemaVersion, Service: subjectService, PlayerID: id.String(), Actions: actions,
		})
	}
}
