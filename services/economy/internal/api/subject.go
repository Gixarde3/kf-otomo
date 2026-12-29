// The player-data subject routes (design/41-player-data-rights.md): Session's privacy
// orchestrator exports or erases everything the economy holds about one player. Internal
// listener, session_economy.key only.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// SubjectStore is the store's export and erase of one player. *store.DB implements it.
type SubjectStore interface {
	ExportSubject(ctx context.Context, playerID uuid.UUID) (store.SubjectExport, error)
	EraseSubject(ctx context.Context, playerID uuid.UUID) ([]store.SubjectAction, error)
}

// subjectService is the service name every subject body carries.
const subjectService = "economy"

type subjectExportBody struct {
	SchemaVersion int                          `json:"schema_version"`
	Service       string                       `json:"service"`
	PlayerID      string                       `json:"player_id"`
	Data          map[string][]json.RawMessage `json:"data"`
	Truncated     map[string]bool              `json:"truncated,omitempty"`
}

type subjectEraseBody struct {
	SchemaVersion int                   `json:"schema_version"`
	Service       string                `json:"service"`
	PlayerID      string                `json:"player_id"`
	Actions       []store.SubjectAction `json:"actions"`
}

// subjectPlayer reads {player_id}, answering 400 validation_failed when it is not a UUID.
func subjectPlayer(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "player_id must be a UUID")
		return uuid.UUID{}, false
	}
	return id, true
}

// ExportSubject serves GET /internal/economy/subjects/{player_id}.
func ExportSubject(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := subjectPlayer(w, r)
		if !ok {
			return
		}
		if d.Subjects == nil {
			d.subjectFailed(w, r, errors.New("no subject store configured"))
			return
		}
		exp, err := d.Subjects.ExportSubject(r.Context(), id)
		if err != nil {
			d.subjectFailed(w, r, err)
			return
		}
		body := subjectExportBody{SchemaVersion: 1, Service: subjectService, PlayerID: id.String(), Data: exp.Data}
		if len(exp.Truncated) > 0 {
			body.Truncated = exp.Truncated
		}
		writeJSON(w, body)
	}
}

// EraseSubject serves DELETE /internal/economy/subjects/{player_id}. Idempotent: a repeat is a 200
// with zero rows.
func EraseSubject(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := subjectPlayer(w, r)
		if !ok {
			return
		}
		if d.Subjects == nil {
			d.subjectFailed(w, r, errors.New("no subject store configured"))
			return
		}
		actions, err := d.Subjects.EraseSubject(r.Context(), id)
		if err != nil {
			d.subjectFailed(w, r, err)
			return
		}
		if d.Logger != nil {
			d.Logger.LogAttrs(r.Context(), slog.LevelInfo, "player data erased",
				slog.String("request_id", RequestID(r.Context())), slog.Int("tables", len(actions)))
		}
		writeJSON(w, subjectEraseBody{SchemaVersion: 1, Service: subjectService, PlayerID: id.String(), Actions: actions})
	}
}

func (d Deps) subjectFailed(w http.ResponseWriter, r *http.Request, err error) {
	if d.Logger != nil {
		d.Logger.LogAttrs(r.Context(), slog.LevelError, "subject call failed",
			slog.String("route", r.Pattern), slog.String("request_id", RequestID(r.Context())), slog.Any("error", err))
	}
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
}
