package api

// The parts of 02-ops-gates the maintenance API adds on top of the record:
// optimistic concurrency with If-Match (R48), the notice id (R49), the admin bar for
// exempting a write class (06-admin-webui §6), the preview_id that proves a write which
// closes more was previewed (R52, 06 §7.6), and POST /api/admin/ops/preview itself
// (§14). The record, its validation, its audit and its keys are maintenance.go's.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/maintenance"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// PreviewPath is the admin preview (§14).
const PreviewPath = "/api/admin/ops/preview"

// fieldDetails names the field a refusal is about.
type fieldDetails struct {
	Field string `json:"field"`
}

// ifMatchRevision reads If-Match: "<revision>" (the record's revision; W/ and the quotes
// are optional). Absent, it is nil, or 428 when required. A value that is not a revision
// is 400.
func ifMatchRevision(w http.ResponseWriter, r *http.Request, required bool) (*int64, bool) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		if required {
			WriteError(w, r, http.StatusPreconditionRequired, "precondition_required",
				`If-Match with the record's revision is required, for example If-Match: "42"`)
			return nil, false
		}
		return nil, true
	}
	revision, err := strconv.ParseInt(strings.Trim(strings.TrimPrefix(raw, "W/"), `"`), 10, 64)
	if err != nil {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
			"If-Match must be the record's revision", fieldDetails{"If-Match"})
		return nil, false
	}
	return &revision, true
}

// recordFromRow is the stored record as the decisions read it.
func recordFromRow(m snapshot.MaintenanceRow) maintenance.Record {
	rec := maintenance.Record{Mode: m.Mode, BlockLogin: m.BlockLogin, StartsAt: utcPtr(m.StartsAt), EndsAt: utcPtr(m.EndsAt),
		WarnLeadSeconds: m.WarnLeadSeconds, ExemptClasses: append([]string{}, m.ExemptClasses...),
		Title: store.Locales(m.Title), Message: store.Locales(m.Message)}
	if m.NoticeID != nil {
		rec.NoticeID = *m.NoticeID
	}
	return rec
}

// recordFromWrite is a validated candidate as the decisions read it.
func recordFromWrite(w store.MaintenanceWrite) maintenance.Record {
	return maintenance.Record{Mode: w.Mode, BlockLogin: w.BlockLogin, StartsAt: utcPtr(w.StartsAt), EndsAt: utcPtr(w.EndsAt),
		WarnLeadSeconds: w.WarnLeadSeconds, ExemptClasses: append([]string{}, w.ExemptClasses...),
		NoticeID: w.NoticeID, Title: w.Title, Message: w.Message}
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// applyGateRules runs the checks that compare a candidate with the stored record, and
// fills in the write's IfRevision and NoticeID. It writes the refusal itself and reports
// false when the request must stop.
func applyGateRules(w http.ResponseWriter, r *http.Request, deps MaintenanceDeps, role servicekey.Role,
	update maintenanceUpdate, write *store.MaintenanceWrite, ifRevision *int64, now time.Time) bool {
	// A missing row is left for the write to report: it reads the row again under the
	// lock and answers the same 503.
	row, err := deps.Store.ReadMaintenance(r.Context())
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeMaintenanceStoreError(w, r, deps.Log, "read maintenance", err)
		return false
	}
	current := recordFromRow(row)
	if update.NoticeID != nil {
		write.NoticeID = strings.TrimSpace(*update.NoticeID)
	}
	next := recordFromWrite(*write)

	if maintenance.AddsWriteExemption(current, next) && role != servicekey.RoleAdmin {
		WriteErrorDetails(w, r, http.StatusForbidden, "forbidden",
			"exempting a write class lets players change state during a window and needs the admin key",
			fieldDetails{"exempt_classes"})
		return false
	}
	if preview := strings.TrimSpace(update.PreviewID); preview != "" || (deps.RequirePreconditions && maintenance.RestrictsMore(current, next)) {
		if preview != maintenance.PreviewID(next, row.Revision) {
			WriteErrorDetails(w, r, http.StatusUnprocessableEntity, "preview_required",
				"closing more of the service needs the preview_id of a preview of exactly this record at this revision",
				fieldDetails{"preview_id"})
			return false
		}
	}
	write.NoticeID = maintenance.NoticeID(current, next, now)
	write.IfRevision = ifRevision
	return true
}

// previewRequest is the preview body (R52, R53): a moment, a class, whether the caller
// is staff, and optionally a candidate record in the PUT's shape. Without a candidate
// the stored record is previewed.
type previewRequest struct {
	Kind        string             `json:"kind"`
	At          *string            `json:"at"`
	Class       string             `json:"class"`
	Staff       bool               `json:"staff"`
	Maintenance *maintenanceUpdate `json:"maintenance"`

	// Kind update (§14; 06-admin-webui §7.6): the sample client, the channel, and
	// optionally a candidate block against a base release, in Config's publish shape.
	Channel          string          `json:"channel"`
	Platform         string          `json:"platform"`
	ClientVersion    string          `json:"client_version"`
	Launcher         string          `json:"launcher"`
	Locale           string          `json:"locale"`
	BaseReleaseID    *int64          `json:"base_release_id"`
	MinClientVersion string          `json:"min_client_version"`
	ClientUpdate     json.RawMessage `json:"client_update"`
}

type classDecision struct {
	Class    string   `json:"class"`
	Bound    []string `json:"bound"`
	Decision string   `json:"decision"`
	Rule     string   `json:"rule"`
}

type previewResponse struct {
	Kind             string          `json:"kind"`
	At               string          `json:"at"`
	Class            string          `json:"class,omitempty"`
	Channel          string          `json:"channel,omitempty"`
	Decision         string          `json:"decision,omitempty"`
	Reason           *string         `json:"reason"`
	Rule             string          `json:"rule,omitempty"`
	EffectiveMode    string          `json:"effective_mode"`
	SnapshotRevision int64           `json:"snapshot_revision"`
	Status           int             `json:"status,omitempty"`
	RetryAfter       int             `json:"retry_after,omitempty"`
	Body             any             `json:"body"`
	ExemptClasses    []string        `json:"exempt_classes"`
	Classes          []classDecision `json:"classes"`
	// Result is the update check's *_client_version_checks_total value (kind update).
	Result    string `json:"result,omitempty"`
	PreviewID string `json:"preview_id"`
}

// MaintenancePreview serves POST /api/admin/ops/preview with kind maintenance (§14): the
// decision, rule and 503 body for one class at a moment, the decision for every class
// with the routes it is bound to, and the preview_id a restricting PUT returns. Any
// staff role; it writes nothing and audits nothing.
func MaintenancePreview(deps MaintenanceDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		role, ok := authorizeStaff(w, r, deps.Keys, servicekey.MaintenanceReadRoles, "the maintenance record")
		if !ok {
			return
		}
		if deps.Store == nil {
			WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "the maintenance record is not available")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maintenanceMaxBody)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		var req previewRequest
		if err := dec.Decode(&req); err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", fmt.Sprintf("the body could not be read: %v", err))
			return
		}
		switch req.Kind {
		case "maintenance", "update":
		default:
			WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "kind must be maintenance or update", fieldDetails{"kind"})
			return
		}
		if _, known := maintenance.ClassNamed(req.Class); req.Class != "" && !known {
			WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "class is not a route class", fieldDetails{"class"})
			return
		}
		now := deps.now()
		at := now
		if req.At != nil {
			parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*req.At))
			if err != nil {
				WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "at must be an RFC 3339 timestamp", fieldDetails{"at"})
				return
			}
			at = parsed.UTC()
		}
		if req.Kind == "update" {
			updatePreview(w, r, deps, req, at)
			return
		}
		row, err := deps.Store.ReadMaintenance(r.Context())
		if err != nil {
			writeMaintenanceStoreError(w, r, deps.Log, "read maintenance", err)
			return
		}
		current := recordFromRow(row)
		rec := current
		if req.Maintenance != nil {
			write, problems := maintenanceWriteFrom(*req.Maintenance, actorFrom(r, role), now)
			if len(problems) > 0 {
				WriteError(w, r, http.StatusBadRequest, "validation_failed", strings.Join(problems, "; "))
				return
			}
			if req.Maintenance.NoticeID != nil {
				write.NoticeID = strings.TrimSpace(*req.Maintenance.NoticeID)
			}
			rec = recordFromWrite(write)
			rec.NoticeID = maintenance.NoticeID(current, rec, now)
		}

		resp := previewResponse{Kind: "maintenance", At: at.Format(time.RFC3339), EffectiveMode: maintenance.EffectiveMode(rec, at),
			SnapshotRevision: row.Revision, ExemptClasses: rec.ExemptClasses, PreviewID: maintenance.PreviewID(rec, row.Revision)}
		if resp.ExemptClasses == nil {
			resp.ExemptClasses = []string{}
		}
		for _, c := range maintenance.Classes {
			d := maintenance.Decide(rec, c.Name, req.Staff, at)
			resp.Classes = append(resp.Classes, classDecision{Class: c.Name, Bound: c.Bound, Decision: d.Decision, Rule: d.Rule})
		}
		if req.Class != "" {
			d := maintenance.Decide(rec, req.Class, req.Staff, at)
			resp.Class, resp.Decision, resp.Rule, resp.Status = req.Class, d.Decision, d.Rule, http.StatusOK
			if d.Decision == maintenance.Block {
				reason := "maintenance"
				body := maintenance.Blocked(rec, row.Revision)
				resp.Reason, resp.Status, resp.RetryAfter, resp.Body = &reason, http.StatusServiceUnavailable, d.RetryAfter, body
			}
		}
		writeJSON(w, r, http.StatusOK, resp)
	}
}
