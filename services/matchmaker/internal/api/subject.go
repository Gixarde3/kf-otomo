// The subject routes (design/41-player-data-rights.md): Session's privacy worker exporting and
// erasing one player's rows here, with matchmaker_session.key.

package api

import (
	"context"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// SubjectStore is the part of the store the subject routes use. *store.DB implements it.
type SubjectStore interface {
	ExportSubject(ctx context.Context, playerID string) (store.SubjectExport, error)
	EraseSubject(ctx context.Context, playerID string) ([]store.SubjectAction, error)
}

type subjectExportBody struct {
	SchemaVersion int                 `json:"schema_version"`
	Service       string              `json:"service"`
	PlayerID      string              `json:"player_id"`
	Data          store.SubjectExport `json:"data"`
	Truncated     map[string]bool     `json:"truncated,omitempty"`
}

type subjectEraseBody struct {
	SchemaVersion int                   `json:"schema_version"`
	Service       string                `json:"service"`
	PlayerID      string                `json:"player_id"`
	Actions       []store.SubjectAction `json:"actions"`
}

func subjectID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "the player id in the path must be a UUID")
		return "", false
	}
	return id.String(), true
}

// SubjectExport serves GET /internal/matchmaker/subjects/{player_id}.
func SubjectExport(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := subjectID(w, r)
		if !ok {
			return
		}
		if d.Subjects == nil {
			logRefusal(d, r, "no subject store configured; refusing the request")
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		data, err := d.Subjects.ExportSubject(r.Context(), id)
		if err != nil {
			logRefusal(d, r, "export subject: "+err.Error())
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		body := subjectExportBody{SchemaVersion: 1, Service: "matchmaker", PlayerID: id, Data: data}
		if len(data.Truncated) > 0 {
			body.Truncated = data.Truncated
		}
		writeJSONStatus(w, http.StatusOK, body)
	}
}

// SubjectErase serves DELETE /internal/matchmaker/subjects/{player_id}. Idempotent.
func SubjectErase(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := subjectID(w, r)
		if !ok {
			return
		}
		if d.Subjects == nil {
			logRefusal(d, r, "no subject store configured; refusing the request")
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		actions, err := d.Subjects.EraseSubject(r.Context(), id)
		if err != nil {
			logRefusal(d, r, "erase subject: "+err.Error())
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		writeJSONStatus(w, http.StatusOK, subjectEraseBody{SchemaVersion: 1, Service: "matchmaker", PlayerID: id, Actions: actions})
	}
}
