// A player's export and erasure for Session's privacy orchestrator
// (design/41-player-data-rights.md §4.1): GET and DELETE /internal/allocator/subjects/{player_id},
// admitted to Session's key, the caller that already asks here for a party's server.

package api

import (
	"context"
	"log/slog"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
)

// SubjectStore is the part of the pool the subject routes use. *pool.Pool implements it.
type SubjectStore interface {
	ExportSubject(ctx context.Context, player uuid.UUID) (pool.SubjectExport, []string, error)
	EraseSubject(ctx context.Context, player uuid.UUID) ([]pool.SubjectAction, error)
}

type subjectExportBody struct {
	SchemaVersion int                `json:"schema_version"`
	Service       string             `json:"service"`
	PlayerID      string             `json:"player_id"`
	Data          pool.SubjectExport `json:"data"`
	Truncated     map[string]bool    `json:"truncated,omitempty"`
}

type subjectEraseBody struct {
	SchemaVersion int                  `json:"schema_version"`
	Service       string               `json:"service"`
	PlayerID      string               `json:"player_id"`
	Actions       []pool.SubjectAction `json:"actions"`
}

func subjectRoutes(store SubjectStore, log *slog.Logger) []Route {
	if store == nil {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	return []Route{
		{Pattern: "GET /internal/allocator/subjects/{player_id}", Role: servicekey.RoleSession, Handler: handleSubjectExport(store, log)},
		{Pattern: "DELETE /internal/allocator/subjects/{player_id}", Role: servicekey.RoleSession, Handler: handleSubjectErase(store, log)},
	}
}

func subjectID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "player_id must be a UUID")
		return uuid.UUID{}, false
	}
	return id, true
}

func handleSubjectExport(store SubjectStore, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := subjectID(w, r)
		if !ok {
			return
		}
		data, truncated, err := store.ExportSubject(r.Context(), id)
		if err != nil {
			log.Error("export subject", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the export failed")
			return
		}
		body := subjectExportBody{SchemaVersion: 1, Service: "allocator", PlayerID: id.String(), Data: data}
		if len(truncated) > 0 {
			body.Truncated = map[string]bool{}
			for _, s := range truncated {
				body.Truncated[s] = true
			}
		}
		WriteJSON(w, http.StatusOK, body)
	}
}

func handleSubjectErase(store SubjectStore, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := subjectID(w, r)
		if !ok {
			return
		}
		actions, err := store.EraseSubject(r.Context(), id)
		if err != nil {
			log.Error("erase subject", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the erasure failed")
			return
		}
		WriteJSON(w, http.StatusOK, subjectEraseBody{SchemaVersion: 1, Service: "allocator", PlayerID: id.String(), Actions: actions})
	}
}
