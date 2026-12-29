// The maintenance record's admin API: GET and PUT /api/admin/ops/maintenance
// (02-ops-gates OG-2, OG-10, R25, R56).

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/maintenance"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// MaintenancePath is the admin route for the maintenance record. The gateway forwards
// /api/admin/... unstripped, so this is both the path the console requests and the
// path registered here (02-ops-gates §7).
const MaintenancePath = "/api/admin/ops/maintenance"

// The limits a maintenance edit is held to. They are the same numbers the screen
// states in its own validation, so a value the form accepts is never refused here for
// a reason the person could not see.
const (
	// MaxMaintenanceMessage is the longest single locale's message, in characters.
	MaxMaintenanceMessage = 2000
	// MaxMaintenanceTitle is the longest single locale's title, in characters.
	MaxMaintenanceTitle = 200
	// MaxExemptClasses caps the exemption list, which is a selection from a registry
	// rather than free text.
	MaxExemptClasses = 64
	// MaxLocaleTag bounds a BCP-47 tag, so a locale key cannot be a paragraph.
	MaxLocaleTag = 35
	// MaxAuditReason bounds the note the trail keeps.
	MaxAuditReason = 500
	// maintenanceMaxBody is the largest PUT body accepted. The record is a few
	// hundred bytes; anything near this is a mistake or a probe.
	maintenanceMaxBody = 32 << 10
)

// Maintenance is the wire form of the one maintenance record.
//
// The localised fields are objects here rather than the jsonb blobs the column
// stores: the console edits a map of text, and a consumer that has to re-encode what
// it was given would be parsing a policy rather than displaying one.
type Maintenance struct {
	Revision        int64             `json:"revision"`
	Mode            string            `json:"mode"`
	BlockLogin      bool              `json:"block_login"`
	StartsAt        *string           `json:"starts_at"`
	EndsAt          *string           `json:"ends_at"`
	WarnLeadSeconds int               `json:"warn_lead_seconds"`
	ExemptClasses   []string          `json:"exempt_classes"`
	NoticeID        *string           `json:"notice_id"`
	Title           map[string]string `json:"title"`
	Message         map[string]string `json:"message"`
	UpdatedBy       string            `json:"updated_by"`
	UpdatedAt       string            `json:"updated_at"`
}

// maintenanceResponse is the GET and PUT body. One wrapper rather than the record at
// the top level, so a later field beside it cannot be mistaken for one of the
// record's own.
type maintenanceResponse struct {
	Maintenance Maintenance `json:"maintenance"`
}

// maintenanceUpdate is the PUT body: the record as the console wants it to be, plus
// the note for the audit trail. Every field the record has is here, because a save
// replaces the record: a field left out would be a field this API silently reset.
type maintenanceUpdate struct {
	Mode            string            `json:"mode"`
	BlockLogin      bool              `json:"block_login"`
	StartsAt        *string           `json:"starts_at"`
	EndsAt          *string           `json:"ends_at"`
	WarnLeadSeconds int               `json:"warn_lead_seconds"`
	ExemptClasses   []string          `json:"exempt_classes"`
	Title           map[string]string `json:"title"`
	Message         map[string]string `json:"message"`
	Reason          string            `json:"reason"`
	// NoticeID optionally names the notice (02-ops-gates R49); absent, the window keeps
	// its id across edits or gets a new one.
	NoticeID *string `json:"notice_id"`
	// PreviewID is the id POST /api/admin/ops/preview returned for exactly this record
	// against this revision. When sent it must match; it is required for a write that
	// closes more only when RequirePreconditions is set.
	PreviewID string `json:"preview_id"`
}

// MaintenanceStore is the persistence the handlers need. *store.DB satisfies it.
type MaintenanceStore interface {
	ReadMaintenance(ctx context.Context) (snapshot.MaintenanceRow, error)
	WriteMaintenance(ctx context.Context, w store.MaintenanceWrite) (snapshot.MaintenanceRow, error)
}

// MaintenanceDeps is everything the handlers need.
type MaintenanceDeps struct {
	// Keys authenticates the caller. A nil *Keys admits nothing, so a deployment
	// without OPS_ADMIN_KEY_PATHS refuses every call rather than opening the route.
	Keys  *servicekey.Keys
	Store MaintenanceStore
	// Rebuilt is called after a successful write, so the enforcers see the new
	// policy on their next request instead of on the next periodic rebuild
	// (snapshot.RebuildInterval). Nil is allowed: the ticker still picks it up.
	Rebuilt func(ctx context.Context) error
	Now     func() time.Time
	Log     *slog.Logger
	// RequirePreconditions is OPS_ADMIN_REQUIRE_PRECONDITIONS: with it, a PUT
	// needs If-Match (428 without) and a write that closes more needs a preview_id (422
	// without), as 02-ops-gates R48 and 06-admin-webui §7.6 describe. Off by default
	// until the console sends both; a value that is sent is checked either way.
	RequirePreconditions bool
	// Current is the snapshot being served, which the update preview evaluates against
	// (02-ops-gates §14). Nil, kind update is unavailable.
	Current func() (snapshot.Built, bool)
}

func (d MaintenanceDeps) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// MaintenanceGet serves the current record to any staff role.
func MaintenanceGet(deps MaintenanceDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authorizeStaff(w, r, deps.Keys, servicekey.MaintenanceReadRoles, "the maintenance record"); !ok {
			return
		}
		if deps.Store == nil {
			WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "the maintenance record is not available")
			return
		}
		row, err := deps.Store.ReadMaintenance(r.Context())
		if err != nil {
			writeMaintenanceStoreError(w, r, deps.Log, "read maintenance", err)
			return
		}
		writeJSON(w, r, http.StatusOK, maintenanceResponse{Maintenance: maintenanceWire(row)})
	}
}

// MaintenancePut replaces the record, then rebuilds the snapshot so enforcers see it
// at once. Every accepted write leaves one ops_audit row (R25).
func MaintenancePut(deps MaintenanceDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		role, ok := authorizeStaff(w, r, deps.Keys, servicekey.MaintenanceWriteRoles, "the maintenance record")
		if !ok {
			return
		}
		if deps.Store == nil {
			WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "the maintenance record is not available")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maintenanceMaxBody)
		dec := json.NewDecoder(r.Body)
		// An unknown field is a client that believes the record has something it does
		// not: silently dropping it would save a policy nobody asked for.
		dec.DisallowUnknownFields()
		var update maintenanceUpdate
		if err := dec.Decode(&update); err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("the body could not be read: %v", err))
			return
		}

		ifRevision, ok := ifMatchRevision(w, r, deps.RequirePreconditions)
		if !ok {
			return
		}
		now := deps.now()
		write, problems := maintenanceWriteFrom(update, actorFrom(r, role), now)
		if len(problems) > 0 {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", strings.Join(problems, "; "))
			return
		}

		if !applyGateRules(w, r, deps, role, update, &write, ifRevision, now) {
			return
		}

		row, err := deps.Store.WriteMaintenance(r.Context(), write)
		if err != nil {
			var stale *store.StaleRevisionError
			if errors.As(err, &stale) {
				WriteErrorDetails(w, r, http.StatusConflict, "stale_revision",
					fmt.Sprintf("maintenance has moved to revision %d; reload it and try again", stale.Current),
					map[string]int64{"current_revision": stale.Current})
				return
			}
			writeMaintenanceStoreError(w, r, deps.Log, "write maintenance", err)
			return
		}

		if deps.Rebuilt != nil {
			// A failed rebuild is not a failed write: the row is committed and the
			// periodic rebuild will pick it up within RebuildInterval, so the caller
			// is told the truth (saved) and the failure is left in the log.
			if err := deps.Rebuilt(r.Context()); err != nil && deps.Log != nil {
				deps.Log.Warn("maintenance saved but the snapshot rebuild failed; the next rebuild will pick it up",
					slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
			}
		}
		writeJSON(w, r, http.StatusOK, maintenanceResponse{Maintenance: maintenanceWire(row)})
	}
}

// maintenanceWire renders a row for the console.
func maintenanceWire(m snapshot.MaintenanceRow) Maintenance {
	exempt := append([]string{}, m.ExemptClasses...)
	sort.Strings(exempt)
	return Maintenance{
		Revision:        m.Revision,
		Mode:            m.Mode,
		BlockLogin:      m.BlockLogin,
		StartsAt:        rfc3339Ptr(m.StartsAt),
		EndsAt:          rfc3339Ptr(m.EndsAt),
		WarnLeadSeconds: m.WarnLeadSeconds,
		ExemptClasses:   exempt,
		NoticeID:        m.NoticeID,
		Title:           store.Locales(m.Title),
		Message:         store.Locales(m.Message),
		UpdatedBy:       m.UpdatedBy,
		UpdatedAt:       m.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// maintenanceWriteFrom validates an update and turns it into the store's input. The
// problems are all reported at once, so a person fixes the form in one pass.
func maintenanceWriteFrom(update maintenanceUpdate, actor actor, now time.Time) (store.MaintenanceWrite, []string) {
	var problems []string

	mode := strings.TrimSpace(update.Mode)
	switch mode {
	case "off", "warning", "hard":
	default:
		problems = append(problems, fmt.Sprintf("mode must be one of off, warning, hard (got %q)", update.Mode))
	}

	title, titleProblems := checkLocales("title", update.Title, MaxMaintenanceTitle)
	problems = append(problems, titleProblems...)
	message, messageProblems := checkLocales("message", update.Message, MaxMaintenanceMessage)
	problems = append(problems, messageProblems...)
	// A window with no text is a player seeing a blank screen, and a window whose
	// mode is off has nothing to say. That is the one rule the message has beyond
	// its length.
	if mode != "off" && mode != "" && !hasText(message) {
		problems = append(problems, "message must say something while maintenance is on")
	}

	startsAt, endsAt, scheduleProblems := checkSchedule(update.StartsAt, update.EndsAt)
	problems = append(problems, scheduleProblems...)
	if startsAt != nil && endsAt != nil && len(scheduleProblems) == 0 {
		// R20, R21: whole minutes, at most 24 hours, not wholly in the past.
		problems = append(problems, maintenance.CheckWindow(*startsAt, *endsAt, now)...)
	}

	if update.WarnLeadSeconds < 0 || update.WarnLeadSeconds > 3600 {
		problems = append(problems, "warn_lead_seconds must be between 0 and 3600")
	}

	exempt, exemptProblems := checkExemptClasses(update.ExemptClasses)
	problems = append(problems, exemptProblems...)
	// R23: every exemption names a route class that can be gated.
	problems = append(problems, maintenance.CheckClasses(exempt)...)

	reason := strings.TrimSpace(update.Reason)
	if len([]rune(reason)) > MaxAuditReason {
		problems = append(problems, fmt.Sprintf("reason must be at most %d characters", MaxAuditReason))
	}
	if actor.id == "" {
		problems = append(problems, "the caller did not identify an actor")
	}

	if len(problems) > 0 {
		return store.MaintenanceWrite{}, problems
	}
	if reason == "" {
		reason = "maintenance updated from the admin API"
	}
	return store.MaintenanceWrite{
		Mode:            mode,
		BlockLogin:      update.BlockLogin,
		StartsAt:        startsAt,
		EndsAt:          endsAt,
		WarnLeadSeconds: update.WarnLeadSeconds,
		ExemptClasses:   exempt,
		Title:           title,
		Message:         message,
		ActorID:         actor.id,
		ActorName:       actor.name,
		Reason:          reason,
	}, nil
}

// checkLocales trims every value, drops the ones that are empty, checks the tag and the
// length, and returns the map to store.
func checkLocales(field string, in map[string]string, max int) (map[string]string, []string) {
	var problems []string
	out := make(map[string]string, len(in))
	for tag, value := range in {
		tag = strings.TrimSpace(tag)
		value = strings.TrimSpace(value)
		if tag == "" {
			problems = append(problems, fmt.Sprintf("%s has an entry with no locale tag", field))
			continue
		}
		if len(tag) > MaxLocaleTag {
			problems = append(problems, fmt.Sprintf("%s locale tag %q is longer than %d characters", field, tag, MaxLocaleTag))
			continue
		}
		if value == "" {
			// An empty locale is the absence of text, not text: dropping it keeps the
			// stored policy identical whichever form a client sent.
			continue
		}
		if n := len([]rune(value)); n > max {
			problems = append(problems, fmt.Sprintf("%s for %q is %d characters, the limit is %d", field, tag, n, max))
			continue
		}
		out[tag] = value
	}
	return out, problems
}

// checkSchedule parses the two ends of a window: both or neither (the table's own
// check), and an end after its start.
func checkSchedule(startsAt, endsAt *string) (*time.Time, *time.Time, []string) {
	start, end := trimmed(startsAt), trimmed(endsAt)
	switch {
	case start == nil && end == nil:
		return nil, nil, nil
	case start == nil || end == nil:
		return nil, nil, []string{"starts_at and ends_at must be given together"}
	}

	var problems []string
	from, err := time.Parse(time.RFC3339, *start)
	if err != nil {
		problems = append(problems, "starts_at must be an RFC 3339 timestamp")
	}
	to, err := time.Parse(time.RFC3339, *end)
	if err != nil {
		problems = append(problems, "ends_at must be an RFC 3339 timestamp")
	}
	if len(problems) == 0 && !to.After(from) {
		problems = append(problems, "ends_at must be after starts_at")
	}
	if len(problems) > 0 {
		return nil, nil, problems
	}
	return &from, &to, nil
}

// checkExemptClasses trims, sorts and de-duplicates the list. A duplicate is a client
// mistake worth reporting; the sort is what makes two equal lists store equal bytes.
func checkExemptClasses(in []string) ([]string, []string) {
	if len(in) > MaxExemptClasses {
		return nil, []string{fmt.Sprintf("exempt_classes holds %d entries, the limit is %d", len(in), MaxExemptClasses)}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	var problems []string
	for _, raw := range in {
		name := strings.TrimSpace(raw)
		if name == "" {
			problems = append(problems, "exempt_classes holds an empty entry")
			continue
		}
		if len([]rune(name)) > 64 {
			problems = append(problems, fmt.Sprintf("exempt class %q is longer than 64 characters", name))
			continue
		}
		if seen[name] {
			problems = append(problems, fmt.Sprintf("exempt class %q is named twice", name))
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out, problems
}

// actor is who to credit for a write: the person the caller says it is acting for,
// falling back to the role of the key itself when the caller names nobody.
type actor struct {
	id   string
	name string
}

// The headers a caller between the console and this service sets so the audit trail
// names a person rather than a key. They are trusted only as far as the service key
// that carried them: a caller holding one can already change the gate.
const (
	actorIDHeader   = "X-Otomo-Actor-Id"
	actorNameHeader = "X-Otomo-Actor-Name"
)

func actorFrom(r *http.Request, role servicekey.Role) actor {
	id := strings.TrimSpace(r.Header.Get(actorIDHeader))
	name := strings.TrimSpace(r.Header.Get(actorNameHeader))
	if id == "" {
		id = "key:" + string(role)
	}
	if name == "" {
		name = "service key (" + string(role) + ")"
	}
	return actor{id: truncate(id, 128), name: truncate(name, 128)}
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// authorizeStaff checks the caller's service key against the roles a route admits, and
// answers a refusal itself. It returns the role the key proved, so a handler that records
// an actor can name it, and whether to carry on.
//
// A nil *Keys matches nothing (servicekey.Keys.Authorize), so a deployment that
// configured no admin keys serves 401 rather than opening the routes it protects.
//
// It lives here beside the first admin route rather than in a file of its own: every
// route in this package is one of the ops admin routes, and the wording it refuses with
// is part of what a caller is told about the thing they asked for.
func authorizeStaff(w http.ResponseWriter, r *http.Request, keys *servicekey.Keys, allowed []servicekey.Role, what string) (servicekey.Role, bool) {
	role, status := keys.Authorize(r.Header.Get("Authorization"), allowed...)
	switch status {
	case http.StatusUnauthorized:
		WriteError(w, r, status, "unauthorized", "a service key is required")
		return "", false
	case http.StatusForbidden:
		WriteError(w, r, status, "forbidden", fmt.Sprintf("this key may not change %s", what))
		return "", false
	}
	return role, true
}

// writeMaintenanceStoreError maps a store failure to the COM-5 envelope. A missing row
// is "unavailable", the same as an unbuilt snapshot: the schema is not the one this
// binary expects, and no retry from the console will fix it.
func writeMaintenanceStoreError(w http.ResponseWriter, r *http.Request, log *slog.Logger, operation string, err error) {
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, http.StatusServiceUnavailable, "unavailable",
			"the maintenance record is missing; run ops migrate")
		return
	}
	if log != nil {
		log.LogAttrs(r.Context(), slog.LevelError, "internal error",
			slog.String("operation", operation), slog.Any("error", err),
			slog.String("request_id", RequestID(r.Context())))
	}
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
}

// writeJSON writes a success body with the request id header the server already set,
// and no-store: the record is an operator's live state, and a cached copy would let a
// second operator save over a policy they never saw.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, body any) {
	encoded, err := json.Marshal(body)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

func trimmed(value *string) *string {
	if value == nil {
		return nil
	}
	text := strings.TrimSpace(*value)
	if text == "" {
		return nil
	}
	return &text
}

func hasText(m map[string]string) bool {
	for _, value := range m {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func rfc3339Ptr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
