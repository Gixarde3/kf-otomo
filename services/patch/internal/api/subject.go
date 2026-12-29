// The subject routes (design/41-player-data-rights.md): Session's privacy worker exporting and
// erasing one player's recordings data, with patch_session.key.

package api

import (
	"context"
	"net/http"
	"strings"

	"uuid"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

// SubjectStore reads and erases one player's recordings data. recording.Repo implements it.
type SubjectStore interface {
	ExportPlayer(ctx context.Context, player string) (recording.PlayerExport, error)
	ErasePlayerCounted(ctx context.Context, player string) ([]recording.Removed, int, map[string]int64, error)
	SHAReferenced(ctx context.Context, sha string) (bool, error)
}

type subjectAction struct {
	Table string `json:"table"`
	Rule  string `json:"rule"`
	Rows  int64  `json:"rows"`
	Note  string `json:"note,omitempty"`
}

// subjectPlayer reads the path's player id: a UUID, in the lower-case text the recording tables
// store a player under.
func subjectPlayer(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "the player id in the path must be a UUID")
		return "", false
	}
	return strings.ToLower(id.String()), true
}

// SubjectExport serves GET /internal/patch/subjects/{player_id}: the player's recordings
// (metadata and ids, never the bytes), the reports they filed, their upload counters and the
// moderation history of what they uploaded.
func SubjectExport(x SubjectStore, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "subject_export", rec) }()
		player, ok := subjectPlayer(rec, r)
		if !ok {
			return
		}
		data, err := x.ExportPlayer(r.Context(), player)
		if err != nil {
			internalError(rec, r)
			return
		}
		body := map[string]any{"schema_version": 1, "service": "patch", "player_id": player, "data": data}
		if len(data.Truncated) > 0 {
			body["truncated"] = data.Truncated
		}
		writeJSON(rec, http.StatusOK, body)
	}
}

// SubjectErase serves DELETE /internal/patch/subjects/{player_id}: the account-erasure hook's
// work (ErasePlayer, then the bytes nothing names any more), answered per table. Idempotent.
func SubjectErase(m SubjectStore, blobs *recording.Blobs, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "subject_erase", rec) }()
		player, ok := subjectPlayer(rec, r)
		if !ok {
			return
		}
		removed, memberships, rows, err := m.ErasePlayerCounted(r.Context(), player)
		if err != nil {
			internalError(rec, r)
			return
		}
		for _, x := range removed {
			dropUnreferenced(r.Context(), m, blobs, x.SHA)
		}
		writeJSON(rec, http.StatusOK, map[string]any{
			"schema_version": 1, "service": "patch", "player_id": player,
			"actions": []subjectAction{
				{Table: "recording", Rule: "deleted", Rows: int64(len(removed)),
					Note: "the recordings the player uploaded, and any recording left with no member; their bytes unless another recording names them"},
				{Table: "recording_player", Rule: "deleted", Rows: int64(memberships), Note: "the player's membership of other players' recordings"},
				{Table: "recording_report", Rule: "deleted", Rows: rows["recording_report"], Note: "the reports the player filed"},
				{Table: "recording_upload_quota", Rule: "deleted", Rows: rows["recording_upload_quota"], Note: "the player's daily upload counters"},
				{Table: "recording_moderation_log", Rule: "kept", Note: "staff actions name a recording and a staff account, not the player"},
			},
		})
	}
}
