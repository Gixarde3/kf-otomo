package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// The audit trail in the shape the Dashboard's merged feed reads (GET /api/admin/dashboard/audit),
// the one Config and Session serve: entries newest first with an opaque next_cursor, filtered by
// actor and time. Without it, a maintenance window or an update gate saved on the admin website
// never appeared on the Audit page, though ops records every one.

const (
	auditFeedDefault = 50
	auditFeedMax     = 200
	auditFeedSource  = "ops"
)

type auditFeedEntry struct {
	ID        int64           `json:"id"`
	At        time.Time       `json:"at"`
	ActorID   string          `json:"actor_id"`
	ActorName string          `json:"actor_name"`
	Source    string          `json:"source"`
	Action    string          `json:"action"`
	Target    string          `json:"target"`
	Details   json.RawMessage `json:"details"`
}

type auditFeedPage struct {
	Entries    []auditFeedEntry `json:"entries"`
	NextCursor *string          `json:"next_cursor"`
}

// auditTarget names what an action changed, for the merged feed's Target column.
func auditTarget(action string) string {
	switch action {
	case store.AuditAction:
		return "maintenance"
	case store.UpdateGateAuditAction:
		return "update_gate"
	default:
		return action
	}
}

// AuditFeed serves GET /api/admin/ops/audit/feed?limit=&cursor=&actor=&from=&to=. The cursor is
// the id of the last entry of the previous page, as a decimal string; callers treat it as opaque.
func AuditFeed(deps ReadDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authorizeStaff(w, r, deps.Keys, servicekey.MaintenanceReadRoles, "the audit trail"); !ok {
			return
		}
		values := r.URL.Query()
		q := store.AuditQuery{Limit: auditFeedDefault, Actor: values.Get("actor")}
		if raw := values.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > auditFeedMax {
				WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
					"limit must be between 1 and "+strconv.Itoa(auditFeedMax), fieldDetails{"limit"})
				return
			}
			q.Limit = n
		}
		if raw := values.Get("cursor"); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || n < 1 {
				WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "cursor is malformed", fieldDetails{"cursor"})
				return
			}
			q.Before = n
		}
		for _, f := range []struct {
			name string
			dst  **time.Time
		}{{"from", &q.From}, {"to", &q.To}} {
			if raw := values.Get(f.name); raw != "" {
				at, err := time.Parse(time.RFC3339, raw)
				if err != nil {
					WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
						f.name+" must be an RFC3339 timestamp", fieldDetails{f.name})
					return
				}
				*f.dst = &at
			}
		}
		if deps.Audit == nil {
			WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "the audit trail is not available")
			return
		}
		rows, err := deps.Audit.ReadAudit(r.Context(), q)
		if err != nil {
			writeMaintenanceStoreError(w, r, deps.Log, "read audit", err)
			return
		}
		page := auditFeedPage{Entries: make([]auditFeedEntry, 0, len(rows))}
		for _, a := range rows {
			details, _ := json.Marshal(map[string]any{"reason": a.Reason, "before": a.Before, "after": a.After})
			page.Entries = append(page.Entries, auditFeedEntry{
				ID: a.ID, At: a.At.UTC(), ActorID: a.ActorID, ActorName: a.ActorName, Source: auditFeedSource,
				Action: a.Action, Target: auditTarget(a.Action), Details: details,
			})
		}
		if len(rows) == q.Limit {
			c := strconv.FormatInt(rows[len(rows)-1].ID, 10)
			page.NextCursor = &c
		}
		writeJSON(w, r, http.StatusOK, page)
	}
}
