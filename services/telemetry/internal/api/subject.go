// The subject routes (design/41-player-data-rights.md): Session's privacy orchestrator exports or
// erases everything filed under one player. They are on the optional internal listener
// (TELEMETRY_INTERNAL_ADDR) behind telemetry_session.key, and never on a gateway.

package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/store"
)

// The internal listener's two routes.
const (
	SubjectExportPattern = "GET /internal/telemetry/subjects/{player_id}"
	SubjectErasePattern  = "DELETE /internal/telemetry/subjects/{player_id}"
)

// InternalRoute is one route of the internal listener, with its class. Class internal: a
// service-key route is never gated.
type InternalRoute struct {
	Pattern string
	Class   string
}

// InternalRoutes is the internal listener's table.
func InternalRoutes() []InternalRoute {
	return []InternalRoute{
		{Pattern: SubjectExportPattern, Class: "internal"},
		{Pattern: SubjectErasePattern, Class: "internal"},
	}
}

// SubjectStore is the database half of the subject routes; *store.DB implements it.
type SubjectStore interface {
	ExportSubject(ctx context.Context, playerHMAC string) (store.Subject, error)
	EraseSubject(ctx context.Context, playerHMAC string) (store.Erased, error)
}

// SubjectDeps is what the subject routes need: the store, the crash log volume and the HMAC key
// the player id is filed under.
type SubjectDeps struct {
	Store   SubjectStore
	Logs    Logs
	HMACKey []byte
	Logger  *slog.Logger
}

// subjectLogLimit bounds the crash log files one export carries inline, newest first.
const subjectLogLimit = 20

// SubjectHandlers returns the internal listener's handlers by pattern.
func SubjectHandlers(d SubjectDeps) map[string]http.Handler {
	return map[string]http.Handler{
		SubjectExportPattern: http.HandlerFunc(d.export),
		SubjectErasePattern:  http.HandlerFunc(d.erase),
	}
}

func (d SubjectDeps) log() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

// subject reads the path's player id and returns it with the HMAC its rows are filed under,
// answering 400 when it is not a UUID.
func (d SubjectDeps) subject(w http.ResponseWriter, r *http.Request) (uuid.UUID, string, bool) {
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "player_id must be a UUID")
		return uuid.UUID{}, "", false
	}
	return id, PlayerHMAC(d.HMACKey, id), true
}

type crashLog struct {
	EventID string `json:"event_id"`
	Text    string `json:"text"`
}

func (d SubjectDeps) export(w http.ResponseWriter, r *http.Request) {
	id, h, ok := d.subject(w, r)
	if !ok {
		return
	}
	sub, err := d.Store.ExportSubject(r.Context(), h)
	if err != nil {
		d.log().ErrorContext(r.Context(), "subject export failed", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	logs := []crashLog{}
	truncated := map[string]bool{}
	for k, v := range sub.Truncated {
		truncated[k] = v
	}
	for _, c := range sub.Crashes {
		if !c.LogStored || d.Logs == nil {
			continue
		}
		if len(logs) == subjectLogLimit {
			truncated["crash_logs"] = true
			break
		}
		eid, err := uuid.Parse(c.ID)
		if err != nil {
			continue
		}
		f, _, err := d.Logs.Open(eid)
		if err != nil {
			continue // swept since the row was read
		}
		text, err := io.ReadAll(io.LimitReader(f, 1<<20))
		_ = f.Close()
		if err == nil {
			logs = append(logs, crashLog{EventID: c.ID, Text: string(text)})
		}
	}
	body := map[string]any{
		"schema_version": 1,
		"service":        "telemetry",
		"player_id":      id.String(),
		"data": map[string]any{
			"client_sessions":        sub.Sessions,
			"device_profiles":        sub.Devices,
			"crash_events":           sub.Crashes,
			"crash_logs":             logs,
			"crash_regression_votes": sub.RegressionVotes,
		},
		// The HMAC the rows are filed under is derived from the player id with the operator's key: a
		// lookup key, not data about the player.
		"withheld": []string{"client_session.player_hmac", "crash_event.player_hmac"},
	}
	if len(truncated) > 0 {
		body["truncated"] = truncated
	}
	writeJSON(w, http.StatusOK, body)
}

type subjectAction struct {
	Table string `json:"table"`
	Rule  string `json:"rule"`
	Rows  int64  `json:"rows"`
	Note  string `json:"note,omitempty"`
}

func (d SubjectDeps) erase(w http.ResponseWriter, r *http.Request) {
	id, h, ok := d.subject(w, r)
	if !ok {
		return
	}
	e, err := d.Store.EraseSubject(r.Context(), h)
	if err != nil {
		d.log().ErrorContext(r.Context(), "subject erase failed", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	// The rows are committed; the files go after. A file left behind by a crash here has no row, and
	// the sweep's orphan pass removes it.
	if d.Logs != nil {
		for _, l := range e.Logs {
			d.Logs.Delete(l)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema_version": 1,
		"service":        "telemetry",
		"player_id":      id.String(),
		"actions": []subjectAction{
			{Table: "client_session", Rule: "deleted", Rows: e.Sessions},
			{Table: "crash_event", Rule: "deleted", Rows: e.Crashes, Note: "with the crash log files they carried"},
			{Table: "crash_regression_vote", Rule: "deleted", Rows: e.RegressionVotes},
			{Table: "device_profile", Rule: "kept", Rows: 0,
				Note: "keyed by the hardware's own hash and shared by every player with that hardware; nothing links it to the player once the sessions are gone"},
			{Table: "crash_group and the daily rollups", Rule: "kept", Rows: 0, Note: "counters with no player key"},
		},
	})
}
