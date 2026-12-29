package api

// The read half of the ops admin API (02-ops-gates §13): GET status, update,
// update/{channel}, classes and audit. Every one of them reads the snapshot the
// enforcers are served, not the tables behind it, so what the console shows is what a
// gateway is deciding with; the exception is the audit trail, which is not in the
// snapshot. Any staff role may read; nothing here writes.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/maintenance"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// The read routes. The gateway forwards /api/admin/... unstripped.
const (
	StatusPath        = "/api/admin/ops/status"
	UpdatePath        = "/api/admin/ops/update"
	UpdateChannelPath = "/api/admin/ops/update/{channel}"
	ClassesPath       = "/api/admin/ops/classes"
	AuditPath         = "/api/admin/ops/audit"
	AuditFeedPath     = "/api/admin/ops/audit/feed"
)

// The audit page's bounds.
const (
	DefaultAuditLimit = 50
	MaxAuditLimit     = 200
)

// AuditStore reads the trail. *store.DB satisfies it.
type AuditStore interface {
	ReadAudit(ctx context.Context, q store.AuditQuery) ([]store.AuditRow, error)
}

// ReadDeps is everything the read routes need.
type ReadDeps struct {
	// Keys authenticates the caller. A nil *Keys admits nothing.
	Keys *servicekey.Keys
	// Current is the snapshot being served (snapshot.Builder.Current).
	Current func() (snapshot.Built, bool)
	Audit   AuditStore
	Now     func() time.Time
	Log     *slog.Logger
	// Enforcers is what the snapshot route recorded, on every copy when it is shared
	// (enforcers.NewShared). Nil reports none seen.
	Enforcers *enforcers.Tracker
	// ExpectedApply is the worst case for a change to be reported held by the enforcers:
	// twice their refresh interval plus the snapshot rebuild interval (ExpectedApply).
	// Zero means DefaultExpectedApply.
	ExpectedApply time.Duration
}

// DefaultExpectedApply is 2 x the enforcers' default 30 s refresh plus the 5 s rebuild
// (ExpectedApply): the change is fetched on one poll and only reported held, in
// If-None-Match, on the next.
const DefaultExpectedApply = 65 * time.Second

func (d ReadDeps) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// ExpectedApply is how long, at worst, until every enforcer reports a change held: the
// snapshot rebuild, one poll of an enforcer refreshing every refresh to fetch it, and a
// second to report it, because an enforcer names the revision it holds only in the
// If-None-Match of the poll after the one that fetched it.
func ExpectedApply(refresh time.Duration) time.Duration {
	return 2*refresh + snapshot.RebuildInterval
}

func (d ReadDeps) expectedApply() time.Duration {
	if d.ExpectedApply > 0 {
		return d.ExpectedApply
	}
	return DefaultExpectedApply
}

// served returns the snapshot being served and the enforcers' reading of it. It writes
// the refusal itself and reports false before the first build, or when the stored policy
// does not read as a snapshot, which an enforcer would refuse too.
func (d ReadDeps) served(w http.ResponseWriter, r *http.Request) (snapshot.Built, gatepolicy.Snapshot, bool) {
	if d.Current == nil {
		WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "no snapshot has been built yet")
		return snapshot.Built{}, gatepolicy.Snapshot{}, false
	}
	built, ok := d.Current()
	if !ok {
		WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "no snapshot has been built yet")
		return snapshot.Built{}, gatepolicy.Snapshot{}, false
	}
	policy, err := Policy(built)
	if err != nil {
		if d.Log != nil {
			d.Log.LogAttrs(r.Context(), slog.LevelError, "internal error", slog.String("operation", "read snapshot"),
				slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
		}
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return snapshot.Built{}, gatepolicy.Snapshot{}, false
	}
	return built, policy, true
}

// Policy is a built snapshot as an enforcer reads it: the same bytes the snapshot route
// serves, through the same parser. The preview and the status decide on this, so they and
// the enforcers agree by construction (R53).
func Policy(b snapshot.Built) (gatepolicy.Snapshot, error) {
	raw, err := snapshot.Marshal(b.Snapshot, b.BuiltAt)
	if err != nil {
		return gatepolicy.Snapshot{}, err
	}
	return gatepolicy.ParseSnapshot(raw)
}

type snapshotStatus struct {
	Revision   int64   `json:"revision"`
	BuiltAt    string  `json:"built_at"`
	AgeSeconds float64 `json:"age_seconds"`
}

type maintenanceStatus struct {
	Mode           string  `json:"mode"`
	Revision       int64   `json:"revision"`
	EffectiveMode  string  `json:"effective_mode"`
	EffectiveUntil *string `json:"effective_until"`
	NoticeID       *string `json:"notice_id"`
}

type channelStatus struct {
	Channel          string          `json:"channel"`
	ReleaseID        int64           `json:"release_id"`
	MinClientVersion string          `json:"min_client_version"`
	ManifestETag     string          `json:"manifest_etag"`
	SyncedAt         string          `json:"synced_at"`
	AgeSeconds       float64         `json:"age_seconds"`
	ClientUpdate     json.RawMessage `json:"client_update,omitempty"`
}

type enforcerStatus struct {
	Role string `json:"role"`
	// Instance is the replica's X-Otomo-Instance, "" when it sent none.
	Instance string `json:"instance"`
	// HeldRevision is the snapshot revision the enforcer last said it held, 0 when none.
	HeldRevision int64   `json:"held_revision"`
	LastSeen     string  `json:"last_seen"`
	AgeSeconds   float64 `json:"age_seconds"`
	// Ahead is true when it polled within 90 s holding a revision above SnapshotRevision:
	// it refuses the current policy as older than its own (enforcers.Ahead).
	Ahead bool `json:"ahead"`
}

type statusResponse struct {
	Snapshot    snapshotStatus    `json:"snapshot"`
	Maintenance maintenanceStatus `json:"maintenance"`
	Update      []channelStatus   `json:"update"`
	// SnapshotRevision is Snapshot.Revision, the one Applied is judged against.
	SnapshotRevision int64 `json:"snapshot_revision"`
	// Applied is true when every enforcer seen in the last 90 s holds SnapshotRevision;
	// AppliedReason says why not (no_enforcers_seen, enforcers_behind, enforcers_ahead).
	Applied              bool             `json:"applied"`
	AppliedReason        string           `json:"applied_reason"`
	ExpectedApplySeconds float64          `json:"expected_apply_seconds"`
	Enforcers            []enforcerStatus `json:"enforcers"`
}

// channels lists the cached channels in the ladder's order, with full blocks when full.
func channels(built snapshot.Built, now time.Time, full bool) []channelStatus {
	out := []channelStatus{}
	for _, name := range []string{"dev", "staging", "live"} {
		ch, ok := built.Snapshot.Update.Channels[name]
		if !ok {
			continue
		}
		c := channelStatus{Channel: name, ReleaseID: ch.ReleaseID, MinClientVersion: ch.MinClientVersion,
			ManifestETag: ch.ManifestETag, SyncedAt: ch.SyncedAt}
		if synced, err := time.Parse(time.RFC3339, ch.SyncedAt); err == nil {
			c.AgeSeconds = now.Sub(synced).Seconds()
		}
		if full {
			c.ClientUpdate = ch.ClientUpdate
			if len(c.ClientUpdate) == 0 {
				c.ClientUpdate = json.RawMessage("null")
			}
		}
		out = append(out, c)
	}
	return out
}

// Status serves GET /api/admin/ops/status: the snapshot's revision and age, maintenance
// as the enforcers read it now (effective mode and until when, never computed in the
// browser, 06-admin-webui §7.2), and each channel's cached release and its age.
func Status(deps ReadDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authorizeStaff(w, r, deps.Keys, servicekey.MaintenanceReadRoles, "ops status"); !ok {
			return
		}
		built, policy, ok := deps.served(w, r)
		if !ok {
			return
		}
		now := deps.now()
		m := policy.Maintenance
		resp := statusResponse{
			Snapshot: snapshotStatus{Revision: built.Snapshot.Revision, BuiltAt: built.BuiltAt.UTC().Format(time.RFC3339),
				AgeSeconds: now.Sub(built.BuiltAt).Seconds()},
			Maintenance: maintenanceStatus{Mode: m.Mode, Revision: built.Snapshot.Maintenance.Revision,
				EffectiveMode: gatepolicy.EffectiveMode(m, now), NoticeID: built.Snapshot.Maintenance.Notice.ID},
			Update:           channels(built, now, false),
			SnapshotRevision: built.Snapshot.Revision,
			Enforcers:        []enforcerStatus{},
		}
		seen := deps.Enforcers.Seen(r.Context(), now)
		for _, e := range seen {
			resp.Enforcers = append(resp.Enforcers, enforcerStatus{Role: string(e.Role), Instance: e.Instance,
				HeldRevision: e.HeldRevision, LastSeen: e.LastSeen.UTC().Format(time.RFC3339), AgeSeconds: now.Sub(e.LastSeen).Seconds(),
				Ahead: enforcers.Ahead(e, built.Snapshot.Revision, now)})
		}
		resp.Applied, resp.AppliedReason = enforcers.Applied(seen, built.Snapshot.Revision, now)
		resp.ExpectedApplySeconds = deps.expectedApply().Seconds()
		if until := gatepolicy.EffectiveUntil(m, now); until != nil {
			s := until.Format(time.RFC3339)
			resp.Maintenance.EffectiveUntil = &s
		}
		writeJSON(w, r, http.StatusOK, resp)
	}
}

type updateResponse struct {
	Revision int64           `json:"revision"`
	Channels []channelStatus `json:"channels"`
	Gates    []snapshot.Gate `json:"gates"`
}

type updateChannelResponse struct {
	Channel string          `json:"channel"`
	Cached  *channelStatus  `json:"cached"`
	Gates   []snapshot.Gate `json:"gates"`
}

// Update serves GET /api/admin/ops/update: every channel's cached release block and the
// operator's gates, as the enforcers hold them. It is read-only, because a gate change is
// a release (R54) or an edit of the gate document.
func Update(deps ReadDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authorizeStaff(w, r, deps.Keys, servicekey.MaintenanceReadRoles, "the update gate"); !ok {
			return
		}
		built, _, ok := deps.served(w, r)
		if !ok {
			return
		}
		gates := built.Snapshot.Update.Gates
		if gates == nil {
			gates = []snapshot.Gate{}
		}
		writeJSON(w, r, http.StatusOK, updateResponse{Revision: built.Snapshot.Revision,
			Channels: channels(built, deps.now(), true), Gates: gates})
	}
}

// UpdateChannel serves GET /api/admin/ops/update/{channel}: one channel's cached block,
// null when nothing is cached (no gate, decision G6), and the operator's gates for it. A
// name outside the ladder is 404, as Patch answers an unknown channel.
func UpdateChannel(deps ReadDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authorizeStaff(w, r, deps.Keys, servicekey.MaintenanceReadRoles, "the update gate"); !ok {
			return
		}
		name := r.PathValue("channel")
		if !validChannel(name) {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such channel")
			return
		}
		built, _, ok := deps.served(w, r)
		if !ok {
			return
		}
		resp := updateChannelResponse{Channel: name, Gates: []snapshot.Gate{}}
		for _, c := range channels(built, deps.now(), true) {
			if c.Channel == name {
				resp.Cached = &c
			}
		}
		for _, g := range built.Snapshot.Update.Gates {
			if g.Channel == name {
				resp.Gates = append(resp.Gates, g)
			}
		}
		writeJSON(w, r, http.StatusOK, resp)
	}
}

type classInfo struct {
	Class string `json:"class"`
	// Gated is false for the classes no window blocks.
	Gated bool `json:"gated"`
	// Exemptible is whether a window may list it; ExemptNeedsAdmin is whether listing it
	// needs the admin role (06-admin-webui §6).
	Exemptible       bool     `json:"exemptible"`
	ExemptNeedsAdmin bool     `json:"exempt_needs_admin"`
	Bound            []string `json:"bound"`
	// Decision is what the served snapshot gives a non-staff request of the class now.
	Decision string `json:"decision"`
	Rule     string `json:"rule"`
}

// Classes serves GET /api/admin/ops/classes: the registry the exemption picker offers,
// with what each class gets from the served snapshot right now.
func Classes(deps ReadDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authorizeStaff(w, r, deps.Keys, servicekey.MaintenanceReadRoles, "the route classes"); !ok {
			return
		}
		_, policy, ok := deps.served(w, r)
		if !ok {
			return
		}
		now := deps.now()
		out := make([]classInfo, 0, len(gatepolicy.Classes))
		for _, c := range gatepolicy.Classes {
			d := gatepolicy.DecideMaintenance(policy.Maintenance, c.Name, false, now)
			bound := c.Bound
			if bound == nil {
				bound = []string{}
			}
			out = append(out, classInfo{Class: c.Name, Gated: c.Gated, Exemptible: c.Gated,
				ExemptNeedsAdmin: c.Gated && maintenance.WriteClass(c.Name), Bound: bound,
				Decision: string(d.Kind), Rule: d.Rule})
		}
		writeJSON(w, r, http.StatusOK, map[string]any{"classes": out})
	}
}

type auditItem struct {
	ID        int64           `json:"id"`
	At        string          `json:"at"`
	ActorID   string          `json:"actor_id"`
	ActorName string          `json:"actor_name"`
	Action    string          `json:"action"`
	Reason    string          `json:"reason"`
	Before    json.RawMessage `json:"before"`
	After     json.RawMessage `json:"after"`
}

type auditResponse struct {
	Items []auditItem `json:"items"`
	// NextBefore is the cursor for the next page, null on the last one.
	NextBefore *int64 `json:"next_before"`
}

// Audit serves GET /api/admin/ops/audit?limit=&before=&action=: the trail newest first.
// before is the id of the last row of the previous page; action is one of the actions ops
// writes. A parameter outside its range is 400 naming it.
func Audit(deps ReadDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authorizeStaff(w, r, deps.Keys, servicekey.MaintenanceReadRoles, "the audit trail"); !ok {
			return
		}
		q := store.AuditQuery{Limit: DefaultAuditLimit}
		values := r.URL.Query()
		if raw := values.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > MaxAuditLimit {
				WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
					"limit must be between 1 and "+strconv.Itoa(MaxAuditLimit), fieldDetails{"limit"})
				return
			}
			q.Limit = n
		}
		if raw := values.Get("before"); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || n < 1 {
				WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "before must be an audit id", fieldDetails{"before"})
				return
			}
			q.Before = n
		}
		if q.Action = strings.TrimSpace(values.Get("action")); q.Action != "" && !slices.Contains(store.AuditActions, q.Action) {
			WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
				"action must be one of "+strings.Join(store.AuditActions, ", "), fieldDetails{"action"})
			return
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
		resp := auditResponse{Items: make([]auditItem, 0, len(rows))}
		for _, a := range rows {
			resp.Items = append(resp.Items, auditItem{ID: a.ID, At: a.At.Format(time.RFC3339), ActorID: a.ActorID,
				ActorName: a.ActorName, Action: a.Action, Reason: a.Reason, Before: a.Before, After: a.After})
		}
		if len(rows) == q.Limit {
			last := rows[len(rows)-1].ID
			resp.NextBefore = &last
		}
		writeJSON(w, r, http.StatusOK, resp)
	}
}
