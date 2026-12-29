// The subject routes (design/41-player-data-rights.md): Session's privacy orchestrator exports or
// erases one player's chat data. They are on the internal listener behind chat_session.key.

package api

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// The two subject routes.
const (
	SubjectExportPattern = "GET /internal/chat/subjects/{player_id}"
	SubjectErasePattern  = "DELETE /internal/chat/subjects/{player_id}"
)

// SubjectStore is the part of *store.Store the subject routes need.
type SubjectStore interface {
	ExportSubject(ctx context.Context, playerID string) ([]store.SubjectMessage, bool, error)
	EraseSubject(ctx context.Context, playerID string) (int64, error)
}

// SettingSubject is the translation consent's half of a subject (design/45 §6). *store.Store
// implements it; a store without it exports and erases messages only.
type SettingSubject interface {
	SubjectSetting(ctx context.Context, playerID string) (*store.SubjectSetting, error)
	EraseSubjectSetting(ctx context.Context, playerID string) (int64, error)
}

// subjectAction is one row of an erase answer: what was done to one table.
type subjectAction struct {
	Table string `json:"table"`
	Rule  string `json:"rule"`
	Rows  int64  `json:"rows"`
	Note  string `json:"note,omitempty"`
}

// subjectPlayer reads and checks the path's player id, answering 400 when it is not a UUID.
func subjectPlayer(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "player_id must be a UUID")
		return "", false
	}
	return id.String(), true
}

// SubjectExport serves GET /internal/chat/subjects/{player_id}: every message the player sent
// that chat still holds, newest first, bounded by store.SubjectExportLimit.
func SubjectExport(st SubjectStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		player, ok := subjectPlayer(w, r)
		if !ok {
			return
		}
		if st == nil {
			WriteInternal(w, r)
			return
		}
		msgs, truncated, err := st.ExportSubject(r.Context(), player)
		if err != nil {
			WriteInternal(w, r)
			return
		}
		data := map[string]any{"messages": msgs}
		if ss, ok := st.(SettingSubject); ok {
			setting, err := ss.SubjectSetting(r.Context(), player)
			if err != nil {
				WriteInternal(w, r)
				return
			}
			data["translation_consent"] = setting
		}
		body := map[string]any{
			"schema_version": 1,
			"service":        "chat",
			"player_id":      player,
			"data":           data,
			// The caller's idempotency key of each send is an implementation detail of a retry and
			// says nothing about the player, so it is not part of the export.
			"withheld": []string{"chat_message.send_key"},
		}
		if truncated {
			body["truncated"] = map[string]bool{"messages": true}
		}
		writeJSON(w, http.StatusOK, body)
	}
}

// SubjectErase serves DELETE /internal/chat/subjects/{player_id}: the player's messages are
// deleted from every channel. Idempotent: a repeat deletes nothing and answers the same shape.
func SubjectErase(st SubjectStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		player, ok := subjectPlayer(w, r)
		if !ok {
			return
		}
		if st == nil {
			WriteInternal(w, r)
			return
		}
		n, err := st.EraseSubject(r.Context(), player)
		if err != nil {
			WriteInternal(w, r)
			return
		}
		actions := []subjectAction{
			{Table: "chat_message", Rule: "deleted", Rows: n,
				Note: "every message the player sent, in every channel; other players' messages stay"},
			{Table: "chat_channel", Rule: "kept", Rows: 0,
				Note: "channels are keyed by party, match or the instance, never by a player"},
		}
		if ss, ok := st.(SettingSubject); ok {
			m, err := ss.EraseSubjectSetting(r.Context(), player)
			if err != nil {
				WriteInternal(w, r)
				return
			}
			actions = append(actions, subjectAction{Table: "chat_player_setting", Rule: "deleted", Rows: m,
				Note: "the player's translation consent"})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"schema_version": 1,
			"service":        "chat",
			"player_id":      player,
			"actions":        actions,
		})
	}
}
