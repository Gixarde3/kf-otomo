package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"
)

// Group is a crash group as the staff API shows it. Every string field is client text (scrubbed, but
// hostile): the API marks the object with text_encoding "plain" and a UI renders it as text.
type Group struct {
	ID                string     `json:"id"`
	Fingerprint       string     `json:"fingerprint"`
	Kind              string     `json:"kind"`
	Type              string     `json:"type"`
	Title             string     `json:"title"`
	Frames            []string   `json:"frames"`
	FirstSeen         time.Time  `json:"first_seen"`
	LastSeen          time.Time  `json:"last_seen"`
	Count             int64      `json:"count"`
	FirstVersion      string     `json:"first_version"`
	LastVersion       string     `json:"last_version"`
	Status            string     `json:"status"`
	Regressed         bool       `json:"regressed"`
	RegressionCount   int        `json:"regression_count"`
	ResolvedInVersion *string    `json:"resolved_in_version"`
	ResolvedInclusive bool       `json:"resolved_inclusive"`
	ResolvedAt        *time.Time `json:"resolved_at"`
	ResolvedBy        *string    `json:"resolved_by"`
	TextEncoding      string     `json:"text_encoding"`
}

const groupCols = `g.id::text, g.fingerprint, g.kind, g.type, g.title, g.frames, g.first_seen, g.last_seen, g.count,
	g.first_version, g.last_version, g.status, g.regressed, g.regression_count, g.resolved_in_version,
	g.resolved_inclusive, g.resolved_at, g.resolved_by`

func scanGroup(row pgx.Row, extra ...any) (Group, error) {
	var g Group
	dest := []any{&g.ID, &g.Fingerprint, &g.Kind, &g.Type, &g.Title, &g.Frames, &g.FirstSeen, &g.LastSeen, &g.Count,
		&g.FirstVersion, &g.LastVersion, &g.Status, &g.Regressed, &g.RegressionCount, &g.ResolvedInVersion,
		&g.ResolvedInclusive, &g.ResolvedAt, &g.ResolvedBy}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return Group{}, err
	}
	g.TextEncoding = "plain"
	if g.Frames == nil {
		g.Frames = []string{}
	}
	return g, nil
}

// GroupFilter selects and orders the crash list. Sort and Desc are chosen from fixed sets by the
// handler; an unknown Sort is the default.
type GroupFilter struct {
	Status  string // "", open, resolved, ignored, regressed
	Version string // a client version that has reported the group
	Sort    string // count, last_seen, first_seen
	Desc    bool
	Limit   int
	Offset  int
}

var sortColumns = map[string]string{
	"count":      "g.count",
	"last_seen":  "g.last_seen",
	"first_seen": "g.first_seen",
}

// ListGroups returns one page of groups and the total that match.
func (d *DB) ListGroups(ctx context.Context, f GroupFilter) ([]Group, int, error) {
	var where []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	switch f.Status {
	case "":
	case "regressed":
		where = append(where, "g.regressed AND g.status = 'open'")
	default:
		add("g.status = ?", f.Status) // the handler admits only the three names
	}
	if f.Version != "" {
		add("EXISTS (SELECT 1 FROM crash_group_dim d WHERE d.group_id = g.id AND d.dim = 'version' AND d.value = ?)", f.Version)
	}
	cond := ""
	if len(where) > 0 {
		cond = "WHERE " + strings.Join(where, " AND ")
	}
	col, ok := sortColumns[f.Sort]
	if !ok {
		col = sortColumns["last_seen"]
	}
	dir := "ASC"
	if f.Desc {
		dir = "DESC"
	}
	args = append(args, f.Limit, f.Offset)
	q := fmt.Sprintf(`SELECT %s, count(*) OVER () FROM crash_group g %s ORDER BY %s %s, g.id LIMIT $%d OFFSET $%d`,
		groupCols, cond, col, dir, len(args)-1, len(args))
	rows, err := d.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Group{}
	total := 0
	for rows.Next() {
		g, err := scanGroup(rows, &total)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, g)
	}
	return out, total, rows.Err()
}

// EventRow is one stored crash event. Report is the scrubbed JSON as stored.
type EventRow struct {
	ID            string          `json:"id"`
	ReceivedAt    time.Time       `json:"received_at"`
	Kind          string          `json:"kind"`
	ClientVersion string          `json:"client_version"`
	ReleaseID     string          `json:"release_id"`
	OS            string          `json:"os"`
	GPU           string          `json:"gpu"`
	Report        json.RawMessage `json:"report"`
	LogStored     bool            `json:"log_stored"`
	LogBytes      int             `json:"log_bytes"`
	TextEncoding  string          `json:"text_encoding"`
}

// DimRow is one breakdown value.
type DimRow struct {
	Dim   string `json:"dim"`
	Value string `json:"value"`
	Count int64  `json:"count"`
}

// DayRow is one day's count.
type DayRow struct {
	Day   string `json:"day"`
	Count int64  `json:"count"`
}

// AuditRow is one triage action.
type AuditRow struct {
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Detail string    `json:"detail"`
}

// GroupDetail is a group with what a staff member needs to triage it.
type GroupDetail struct {
	Group        Group      `json:"group"`
	Events       []EventRow `json:"events"`
	Breakdown    []DimRow   `json:"breakdown"`
	Daily        []DayRow   `json:"daily"`
	Audit        []AuditRow `json:"audit"`
	TextEncoding string     `json:"text_encoding"`
}

// GetGroup returns one group's detail, or ErrNotFound.
func (d *DB) GetGroup(ctx context.Context, id uuid.UUID) (GroupDetail, error) {
	var det GroupDetail
	g, err := scanGroup(d.Pool.QueryRow(ctx, `SELECT `+groupCols+` FROM crash_group g WHERE g.id = $1::uuid`, id.String()))
	if errors.Is(err, pgx.ErrNoRows) {
		return det, ErrNotFound
	}
	if err != nil {
		return det, err
	}
	det.Group = g
	det.TextEncoding = "plain"

	rows, err := d.Pool.Query(ctx, `
		SELECT id::text, received_at, kind, client_version, release_id, os, gpu, report, log_stored, log_bytes
		FROM crash_event WHERE group_id = $1::uuid ORDER BY received_at DESC, id DESC LIMIT 50`, id.String())
	if err != nil {
		return det, err
	}
	det.Events = []EventRow{}
	for rows.Next() {
		var e EventRow
		var rep []byte
		if err := rows.Scan(&e.ID, &e.ReceivedAt, &e.Kind, &e.ClientVersion, &e.ReleaseID, &e.OS, &e.GPU, &rep, &e.LogStored, &e.LogBytes); err != nil {
			rows.Close()
			return det, err
		}
		e.Report, e.TextEncoding = rep, "plain"
		det.Events = append(det.Events, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return det, err
	}

	rows, err = d.Pool.Query(ctx, `SELECT dim, value, count FROM crash_group_dim WHERE group_id = $1::uuid ORDER BY dim, count DESC, value`, id.String())
	if err != nil {
		return det, err
	}
	det.Breakdown = []DimRow{}
	for rows.Next() {
		var r DimRow
		if err := rows.Scan(&r.Dim, &r.Value, &r.Count); err != nil {
			rows.Close()
			return det, err
		}
		det.Breakdown = append(det.Breakdown, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return det, err
	}

	rows, err = d.Pool.Query(ctx, `
		SELECT to_char(day, 'YYYY-MM-DD'), count FROM crash_group_daily
		WHERE group_id = $1::uuid AND day >= (now() AT TIME ZONE 'UTC')::date - 89 ORDER BY day`, id.String())
	if err != nil {
		return det, err
	}
	det.Daily = []DayRow{}
	for rows.Next() {
		var r DayRow
		if err := rows.Scan(&r.Day, &r.Count); err != nil {
			rows.Close()
			return det, err
		}
		det.Daily = append(det.Daily, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return det, err
	}

	rows, err = d.Pool.Query(ctx, `SELECT at, actor, action, detail FROM crash_audit WHERE group_id = $1::uuid ORDER BY at DESC, id DESC LIMIT 20`, id.String())
	if err != nil {
		return det, err
	}
	det.Audit = []AuditRow{}
	for rows.Next() {
		var r AuditRow
		if err := rows.Scan(&r.At, &r.Actor, &r.Action, &r.Detail); err != nil {
			rows.Close()
			return det, err
		}
		det.Audit = append(det.Audit, r)
	}
	rows.Close()
	return det, rows.Err()
}

// LogOf reports whether event eventID of group groupID has a stored log.
func (d *DB) LogOf(ctx context.Context, groupID, eventID uuid.UUID) (stored bool, err error) {
	err = d.Pool.QueryRow(ctx, `SELECT log_stored FROM crash_event WHERE id = $1::uuid AND group_id = $2::uuid`,
		eventID.String(), groupID.String()).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotFound
	}
	return stored, err
}

// Resolve marks a group resolved. fixedIn, when non-empty, is the version the fix ships in (a report
// from it or newer reopens the group); empty means "resolved as of the last version that had it" (only
// a strictly newer report reopens it).
func (d *DB) Resolve(ctx context.Context, id uuid.UUID, fixedIn, actor string) (Group, error) {
	var fixed *string
	if fixedIn != "" {
		fixed = &fixedIn
	}
	return d.transition(ctx, id, actor, "resolve", fixedIn, `
		UPDATE crash_group SET status = 'resolved', regressed = false,
			resolved_in_version = COALESCE($2::text, last_version), resolved_inclusive = ($2::text IS NOT NULL),
			resolved_at = now(), resolved_by = $3::text, updated_at = now()
		WHERE id = $1::uuid`, id.String(), fixed, actor)
}

// Ignore marks a group ignored: it still counts, and no report ever reopens it.
func (d *DB) Ignore(ctx context.Context, id uuid.UUID, actor string) (Group, error) {
	return d.transition(ctx, id, actor, "ignore", "", `
		UPDATE crash_group SET status = 'ignored', regressed = false, updated_at = now()
		WHERE id = $1::uuid`, id.String())
}

// Reopen marks a group open again by hand.
func (d *DB) Reopen(ctx context.Context, id uuid.UUID, actor string) (Group, error) {
	return d.transition(ctx, id, actor, "reopen", "", `
		UPDATE crash_group SET status = 'open', regressed = false, resolved_in_version = NULL,
			resolved_inclusive = false, resolved_at = NULL, resolved_by = NULL, updated_at = now()
		WHERE id = $1::uuid`, id.String())
}

// transition runs one triage update and its audit row in one transaction.
func (d *DB) transition(ctx context.Context, id uuid.UUID, actor, action, detail, update string, args ...any) (Group, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return Group{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ct, err := tx.Exec(ctx, update, args...)
	if err != nil {
		return Group{}, err
	}
	if ct.RowsAffected() == 0 {
		return Group{}, ErrNotFound
	}
	// A new decision starts a new tally of regression votes.
	if _, err := tx.Exec(ctx, `DELETE FROM crash_regression_vote WHERE group_id = $1::uuid`, id.String()); err != nil {
		return Group{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO crash_audit (group_id, actor, action, detail) VALUES ($1::uuid, $2, $3, $4)`,
		id.String(), actor, action, detail); err != nil {
		return Group{}, err
	}
	g, err := scanGroup(tx.QueryRow(ctx, `SELECT `+groupCols+` FROM crash_group g WHERE g.id = $1::uuid`, id.String()))
	if err != nil {
		return Group{}, err
	}
	return g, tx.Commit(ctx)
}

// --- rollup reads -----------------------------------------------------------------------------

// SessionDay is one row of the session rollup, as sums and counts.
type SessionDay struct {
	Day           string  `json:"day"`
	ClientVersion string  `json:"client_version"`
	OS            string  `json:"os"`
	GPUVendor     string  `json:"gpu_vendor"`
	Sessions      int64   `json:"sessions"`
	SessionsEnded int64   `json:"sessions_ended"`
	LengthSSum    int64   `json:"length_s_sum"`
	HitchSum      int64   `json:"hitch_sum"`
	FrameN        int64   `json:"frame_n"`
	FrameP50Sum   float64 `json:"frame_p50_sum"`
	FrameP95Sum   float64 `json:"frame_p95_sum"`
	FrameP99Sum   float64 `json:"frame_p99_sum"`
	BootN         int64   `json:"boot_n"`
	BootMSSum     int64   `json:"boot_ms_sum"`
	PatchN        int64   `json:"patch_n"`
	PatchMSSum    int64   `json:"patch_ms_sum"`
	MatchN        int64   `json:"match_n"`
	MatchMSSum    int64   `json:"match_ms_sum"`
	RTTN          int64   `json:"rtt_n"`
	RTTP50Sum     float64 `json:"rtt_p50_sum"`
	RTTP95Sum     float64 `json:"rtt_p95_sum"`
	LossN         int64   `json:"loss_n"`
	LossPctSum    float64 `json:"loss_pct_sum"`
	Crashes       int64   `json:"crashes"`
}

// MaxOverviewRows bounds one overview response.
const MaxOverviewRows = 5000

// SessionOverview returns the last `days` days of the session rollup, newest first.
func (d *DB) SessionOverview(ctx context.Context, days int) ([]SessionDay, error) {
	rows, err := d.Pool.Query(ctx, `
		SELECT to_char(day, 'YYYY-MM-DD'), client_version, os, gpu_vendor, sessions, sessions_ended, length_s_sum, hitch_sum,
			frame_n, frame_p50_sum, frame_p95_sum, frame_p99_sum, boot_n, boot_ms_sum, patch_n, patch_ms_sum,
			match_n, match_ms_sum, rtt_n, rtt_p50_sum, rtt_p95_sum, loss_n, loss_pct_sum, crashes
		FROM session_daily WHERE day >= (now() AT TIME ZONE 'UTC')::date - $1::int
		ORDER BY day DESC, client_version, os, gpu_vendor LIMIT $2`, days, MaxOverviewRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SessionDay{}
	for rows.Next() {
		var r SessionDay
		if err := rows.Scan(&r.Day, &r.ClientVersion, &r.OS, &r.GPUVendor, &r.Sessions, &r.SessionsEnded, &r.LengthSSum, &r.HitchSum,
			&r.FrameN, &r.FrameP50Sum, &r.FrameP95Sum, &r.FrameP99Sum, &r.BootN, &r.BootMSSum, &r.PatchN, &r.PatchMSSum,
			&r.MatchN, &r.MatchMSSum, &r.RTTN, &r.RTTP50Sum, &r.RTTP95Sum, &r.LossN, &r.LossPctSum, &r.Crashes); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EventDay is one row of the gameplay-event rollup. Prop is empty for the plain count.
type EventDay struct {
	Day   string   `json:"day"`
	Name  string   `json:"name"`
	Prop  string   `json:"prop,omitempty"`
	Value string   `json:"value,omitempty"`
	Count int64    `json:"count"`
	N     *int64   `json:"n,omitempty"`
	Sum   *float64 `json:"sum,omitempty"`
	Min   *float64 `json:"min,omitempty"`
	Max   *float64 `json:"max,omitempty"`
}

// EventOverview returns the last `days` days of event counts, enum/bool breakdowns and numeric stats.
func (d *DB) EventOverview(ctx context.Context, days int) ([]EventDay, error) {
	rows, err := d.Pool.Query(ctx, `
		SELECT to_char(day, 'YYYY-MM-DD'), name, ''::text, ''::text, count, NULL::bigint, NULL::double precision, NULL::double precision, NULL::double precision
		  FROM analytics_event_daily WHERE day >= (now() AT TIME ZONE 'UTC')::date - $1::int
		UNION ALL
		SELECT to_char(day, 'YYYY-MM-DD'), name, prop, value, count, NULL, NULL, NULL, NULL
		  FROM analytics_event_prop_daily WHERE day >= (now() AT TIME ZONE 'UTC')::date - $1::int
		UNION ALL
		SELECT to_char(day, 'YYYY-MM-DD'), name, prop, ''::text, 0::bigint, n, sum, min, max
		  FROM analytics_event_metric_daily WHERE day >= (now() AT TIME ZONE 'UTC')::date - $1::int
		ORDER BY 1 DESC, 2, 3, 4 LIMIT $2`, days, MaxOverviewRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EventDay{}
	for rows.Next() {
		var r EventDay
		if err := rows.Scan(&r.Day, &r.Name, &r.Prop, &r.Value, &r.Count, &r.N, &r.Sum, &r.Min, &r.Max); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
