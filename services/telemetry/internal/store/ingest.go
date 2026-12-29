package store

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/ingest"
	"github.com/otomo-live/otomo/services/telemetry/internal/schema"
	"github.com/otomo-live/otomo/services/telemetry/internal/version"
)

// BatchWrite is one validated batch and who sent it.
type BatchWrite struct {
	PlayerHMAC string
	Now        time.Time
	Batch      *ingest.Batch
}

// BatchResult reports what the write did beyond what the batch said.
type BatchResult struct {
	Orphans int // session_end events with no session_start on record
}

// WriteBatch stores a batch in one transaction. A write that finds no partition for the current month
// creates the partitions and tries once more.
func (d *DB) WriteBatch(ctx context.Context, w BatchWrite) (BatchResult, error) {
	res, err := d.writeBatch(ctx, w)
	if err != nil && noPartition(err) {
		if perr := d.EnsurePartitions(ctx, w.Now); perr != nil {
			return BatchResult{}, perr
		}
		return d.writeBatch(ctx, w)
	}
	return res, err
}

func (d *DB) writeBatch(ctx context.Context, w BatchWrite) (BatchResult, error) {
	var res BatchResult
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	b := w.Batch
	if s := b.Start; s != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_profile (hash, os, cpu, gpu, gpu_vendor, vram_mb, ram_mb, resolution, first_seen, last_seen)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
			ON CONFLICT (hash) DO UPDATE SET last_seen = EXCLUDED.last_seen`,
			s.DeviceHash(), s.OS, s.CPU, s.GPU, s.GPUVendor(), s.VRAMMB, s.RAMMB, s.Resolution, w.Now); err != nil {
			return res, fmt.Errorf("device profile: %w", err)
		}
		// Two concurrent starts of one session (a retry racing its original) must not both pass the NOT EXISTS
		// below: a transaction-scoped lock on the session id makes the second wait and then see the first.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, b.SessionID); err != nil {
			return res, fmt.Errorf("lock session: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO client_session (session_id, player_hmac, started_at, client_version, release_id, os, gpu_vendor, device_hash, locale)
			SELECT $1::uuid, $2, $3::timestamptz, $4, $5, $6, $7, $8, $9
			WHERE NOT EXISTS (
				SELECT 1 FROM client_session
				WHERE session_id = $1::uuid AND started_at >= $3::timestamptz - interval '3 days')`,
			b.SessionID, w.PlayerHMAC, w.Now, s.ClientVersion, s.ReleaseID, s.OSBucket(), s.GPUVendor(), s.DeviceHash(), s.Locale)
		if err != nil {
			return res, fmt.Errorf("session start: %w", err)
		}
		if tag.RowsAffected() == 1 { // a retried batch must not count a run twice
			if err := rollup(ctx, tx, w.Now, s.ClientVersion, s.OSBucket(), s.GPUVendor(), delta{Sessions: 1}); err != nil {
				return res, err
			}
		}
	}

	if e := b.End; e != nil {
		var (
			ver, osb, vendor string
			startedAt        time.Time
		)
		err := tx.QueryRow(ctx, `
			UPDATE client_session SET ended_at = $3, length_s = $4, hitch_count = $5,
				frame_p50_ms = $6, frame_p95_ms = $7, frame_p99_ms = $8,
				boot_ms = $9, patch_ms = $10, match_ms = $11,
				rtt_p50_ms = $12, rtt_p95_ms = $13, loss_pct = $14
			WHERE session_id = $1::uuid AND player_hmac = $2 AND ended_at IS NULL
			  AND started_at >= $3::timestamptz - interval '8 days'
			RETURNING client_version, os, gpu_vendor, started_at`,
			b.SessionID, w.PlayerHMAC, w.Now, e.LengthS, e.HitchCount,
			pctField(e.Frame, 50), pctField(e.Frame, 95), pctField(e.Frame, 99),
			e.BootMS, e.PatchMS, e.MatchMS,
			pctField(e.RTT, 50), pctField(e.RTT, 95), e.LossPct,
		).Scan(&ver, &osb, &vendor, &startedAt)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			res.Orphans++
		case err != nil:
			return res, fmt.Errorf("session end: %w", err)
		default:
			// Attributed to the day the run started, so sessions and sessions_ended describe one cohort.
			if err := rollup(ctx, tx, startedAt, ver, osb, vendor, endDelta(e)); err != nil {
				return res, err
			}
		}
	}

	if err := writeEvents(ctx, tx, w.Now, b.Events); err != nil {
		return res, err
	}
	if err := tx.Commit(ctx); err != nil {
		return res, err
	}
	return res, nil
}

func pctField(p *ingest.Pct, which int) *float64 {
	if p == nil {
		return nil
	}
	var v float64
	switch which {
	case 50:
		v = p.P50
	case 95:
		v = p.P95
	default:
		v = p.P99
	}
	return &v
}

// delta is what one event adds to a session_daily row.
type delta struct {
	Sessions, Ended, LengthS, Hitch int64
	FrameN                          int64
	F50, F95, F99                   float64
	BootN, BootSum                  int64
	PatchN, PatchSum                int64
	MatchN, MatchSum                int64
	RTTN                            int64
	R50, R95                        float64
	LossN                           int64
	LossSum                         float64
	Crashes                         int64
}

func endDelta(e *ingest.SessionEnd) delta {
	d := delta{Ended: 1, LengthS: int64(e.LengthS), Hitch: int64(e.HitchCount)}
	if e.Frame != nil {
		d.FrameN, d.F50, d.F95, d.F99 = 1, e.Frame.P50, e.Frame.P95, e.Frame.P99
	}
	if e.BootMS != nil {
		d.BootN, d.BootSum = 1, int64(*e.BootMS)
	}
	if e.PatchMS != nil {
		d.PatchN, d.PatchSum = 1, int64(*e.PatchMS)
	}
	if e.MatchMS != nil {
		d.MatchN, d.MatchSum = 1, int64(*e.MatchMS)
	}
	if e.RTT != nil {
		d.RTTN, d.R50, d.R95 = 1, e.RTT.P50, e.RTT.P95
	}
	if e.LossPct != nil {
		d.LossN, d.LossSum = 1, *e.LossPct
	}
	return d
}

// MaxRollupKeysPerDay bounds the distinct (version, OS, GPU vendor) rows one day of session_daily may hold.
// The key parts are low-cardinality by construction, but a client chooses them, so the table must not rely
// on that: past this many rows a new combination is counted under ("other", "other", "other"). A variable,
// not a constant, so a test can lower it.
var MaxRollupKeysPerDay = 1000

func rollup(ctx context.Context, q execer, at time.Time, ver, osb, vendor string, d delta) error {
	var exists bool
	var rows int
	if err := q.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM session_daily WHERE day = ($1::timestamptz AT TIME ZONE 'UTC')::date
				AND client_version = $2 AND os = $3 AND gpu_vendor = $4),
			(SELECT count(*) FROM session_daily WHERE day = ($1::timestamptz AT TIME ZONE 'UTC')::date)`,
		at, ver, osb, vendor).Scan(&exists, &rows); err != nil {
		return fmt.Errorf("session rollup keys: %w", err)
	}
	if !exists && rows >= MaxRollupKeysPerDay {
		ver, osb, vendor = version.Other, version.Other, version.Other
	}
	_, err := q.Exec(ctx, `
		INSERT INTO session_daily (day, client_version, os, gpu_vendor,
			sessions, sessions_ended, length_s_sum, hitch_sum,
			frame_n, frame_p50_sum, frame_p95_sum, frame_p99_sum,
			boot_n, boot_ms_sum, patch_n, patch_ms_sum, match_n, match_ms_sum,
			rtt_n, rtt_p50_sum, rtt_p95_sum, loss_n, loss_pct_sum, crashes)
		VALUES (($1::timestamptz AT TIME ZONE 'UTC')::date, $2, $3, $4,
			$5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24)
		ON CONFLICT (day, client_version, os, gpu_vendor) DO UPDATE SET
			sessions = session_daily.sessions + EXCLUDED.sessions,
			sessions_ended = session_daily.sessions_ended + EXCLUDED.sessions_ended,
			length_s_sum = session_daily.length_s_sum + EXCLUDED.length_s_sum,
			hitch_sum = session_daily.hitch_sum + EXCLUDED.hitch_sum,
			frame_n = session_daily.frame_n + EXCLUDED.frame_n,
			frame_p50_sum = session_daily.frame_p50_sum + EXCLUDED.frame_p50_sum,
			frame_p95_sum = session_daily.frame_p95_sum + EXCLUDED.frame_p95_sum,
			frame_p99_sum = session_daily.frame_p99_sum + EXCLUDED.frame_p99_sum,
			boot_n = session_daily.boot_n + EXCLUDED.boot_n,
			boot_ms_sum = session_daily.boot_ms_sum + EXCLUDED.boot_ms_sum,
			patch_n = session_daily.patch_n + EXCLUDED.patch_n,
			patch_ms_sum = session_daily.patch_ms_sum + EXCLUDED.patch_ms_sum,
			match_n = session_daily.match_n + EXCLUDED.match_n,
			match_ms_sum = session_daily.match_ms_sum + EXCLUDED.match_ms_sum,
			rtt_n = session_daily.rtt_n + EXCLUDED.rtt_n,
			rtt_p50_sum = session_daily.rtt_p50_sum + EXCLUDED.rtt_p50_sum,
			rtt_p95_sum = session_daily.rtt_p95_sum + EXCLUDED.rtt_p95_sum,
			loss_n = session_daily.loss_n + EXCLUDED.loss_n,
			loss_pct_sum = session_daily.loss_pct_sum + EXCLUDED.loss_pct_sum,
			crashes = session_daily.crashes + EXCLUDED.crashes`,
		at, ver, osb, vendor,
		d.Sessions, d.Ended, d.LengthS, d.Hitch,
		d.FrameN, d.F50, d.F95, d.F99,
		d.BootN, d.BootSum, d.PatchN, d.PatchSum, d.MatchN, d.MatchSum,
		d.RTTN, d.R50, d.R95, d.LossN, d.LossSum, d.Crashes)
	if err != nil {
		return fmt.Errorf("session rollup: %w", err)
	}
	return nil
}

func writeEvents(ctx context.Context, q execer, now time.Time, events []ingest.Event) error {
	if len(events) == 0 {
		return nil
	}
	type pv struct{ name, prop, value string }
	type pm struct{ name, prop string }
	type stat struct {
		n        int64
		sum      float64
		min, max float64
	}
	counts := map[string]int64{}
	values := map[pv]int64{}
	metrics := map[pm]*stat{}
	for _, e := range events {
		counts[e.Name]++
		for prop, v := range e.Props {
			switch v.Kind {
			case schema.KindEnum, schema.KindBool:
				values[pv{e.Name, prop, v.Enum}]++
			case schema.KindInt, schema.KindFloat:
				k := pm{e.Name, prop}
				s := metrics[k]
				if s == nil {
					s = &stat{min: v.Num, max: v.Num}
					metrics[k] = s
				}
				s.n++
				s.sum += v.Num
				if v.Num < s.min {
					s.min = v.Num
				}
				if v.Num > s.max {
					s.max = v.Num
				}
			}
		}
	}
	for name, n := range counts {
		if _, err := q.Exec(ctx, `
			INSERT INTO analytics_event_daily (day, name, count)
			VALUES (($1::timestamptz AT TIME ZONE 'UTC')::date, $2, $3)
			ON CONFLICT (day, name) DO UPDATE SET count = analytics_event_daily.count + EXCLUDED.count`,
			now, name, n); err != nil {
			return fmt.Errorf("event count: %w", err)
		}
	}
	for k, n := range values {
		if _, err := q.Exec(ctx, `
			INSERT INTO analytics_event_prop_daily (day, name, prop, value, count)
			VALUES (($1::timestamptz AT TIME ZONE 'UTC')::date, $2, $3, $4, $5)
			ON CONFLICT (day, name, prop, value) DO UPDATE SET count = analytics_event_prop_daily.count + EXCLUDED.count`,
			now, k.name, k.prop, k.value, n); err != nil {
			return fmt.Errorf("event prop count: %w", err)
		}
	}
	for k, s := range metrics {
		if _, err := q.Exec(ctx, `
			INSERT INTO analytics_event_metric_daily (day, name, prop, n, sum, min, max)
			VALUES (($1::timestamptz AT TIME ZONE 'UTC')::date, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (day, name, prop) DO UPDATE SET
				n = analytics_event_metric_daily.n + EXCLUDED.n,
				sum = analytics_event_metric_daily.sum + EXCLUDED.sum,
				min = LEAST(analytics_event_metric_daily.min, EXCLUDED.min),
				max = GREATEST(analytics_event_metric_daily.max, EXCLUDED.max)`,
			now, k.name, k.prop, s.n, s.sum, s.min, s.max); err != nil {
			return fmt.Errorf("event metric: %w", err)
		}
	}
	return nil
}

// --- crashes ------------------------------------------------------------------------------------

// MaxDimValues is how many distinct values one group keeps per breakdown dimension.
const MaxDimValues = 50

// CrashWrite is one validated, scrubbed crash report.
type CrashWrite struct {
	EventID       uuid.UUID
	PlayerHMAC    string
	Now           time.Time
	Report        *ingest.CrashReport
	ReportJSON    []byte
	Fingerprint   string
	Frames        []string // the normalised frames the fingerprint used
	LogStored     bool
	LogBytes      int
	LogSHA256     string
	LogVolume     string // the id of the volume the log was written to (logstore.Store.VolumeID); empty without a log
	GroupEventCap int
	// KeepFirst is how many of a group's oldest events are never trimmed, PerPlayerCap how many events one
	// player may hold in a group, GroupLogCap how many of a group's events may keep a log file, and
	// RegressionMinPlayers how many distinct players must report a qualifying version before a resolved
	// group is reopened. Zero values mean 5, 3, 10 and 3.
	KeepFirst            int
	PerPlayerCap         int
	GroupLogCap          int
	RegressionMinPlayers int
}

func (w *CrashWrite) defaults() {
	if w.KeepFirst <= 0 {
		w.KeepFirst = 5
	}
	if w.KeepFirst >= w.GroupEventCap {
		w.KeepFirst = w.GroupEventCap / 2
	}
	if w.PerPlayerCap <= 0 {
		w.PerPlayerCap = 3
	}
	if w.GroupLogCap <= 0 {
		w.GroupLogCap = 10
	}
	if w.RegressionMinPlayers <= 0 {
		w.RegressionMinPlayers = 3
	}
}

// CrashResult reports what the write did to the group.
type CrashResult struct {
	GroupID    uuid.UUID
	NewGroup   bool
	Regressed  bool
	TrimmedLog []uuid.UUID // events the caps pushed out (or whose log they gave up) that had a log file to delete
	LogDropped bool        // the new event itself was trimmed, so its log file must go too
}

// WriteCrash stores a crash report: it finds or creates the group, applies the regression rule, stores
// the event, trims the group to its cap and updates the breakdown counters, all in one transaction.
func (d *DB) WriteCrash(ctx context.Context, w CrashWrite) (CrashResult, error) {
	res, err := d.writeCrash(ctx, w)
	if err != nil && noPartition(err) {
		return CrashResult{}, err // crashes touch no partitioned table
	}
	return res, err
}

func (d *DB) writeCrash(ctx context.Context, w CrashWrite) (CrashResult, error) {
	var res CrashResult
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	w.defaults()
	r := w.Report
	if w.Frames == nil {
		w.Frames = []string{} // a report with no frames is an empty array, not NULL
	}
	var (
		gid          string
		status, last string
		resolvedIn   *string
		inclusive    bool
	)
	sel := func() error {
		return tx.QueryRow(ctx, `
			SELECT id::text, status, last_version, resolved_in_version, resolved_inclusive
			FROM crash_group WHERE fingerprint = $1 FOR UPDATE`, w.Fingerprint,
		).Scan(&gid, &status, &last, &resolvedIn, &inclusive)
	}
	err = sel()
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `
			INSERT INTO crash_group (fingerprint, kind, type, title, frames, first_seen, last_seen, count, first_version, last_version)
			VALUES ($1, $2, $3, $4, $5, $6, $6, 1, $7, $7)
			ON CONFLICT (fingerprint) DO NOTHING
			RETURNING id::text`,
			w.Fingerprint, r.Kind, r.Type, title(r), w.Frames, w.Now, r.ClientVersion,
		).Scan(&gid)
		switch {
		case err == nil:
			res.NewGroup = true
		case errors.Is(err, pgx.ErrNoRows): // another request created it between our read and our insert
			if err := sel(); err != nil {
				return res, fmt.Errorf("find group: %w", err)
			}
		default:
			return res, fmt.Errorf("create group: %w", err)
		}
	} else if err != nil {
		return res, fmt.Errorf("find group: %w", err)
	}
	if u, perr := uuid.Parse(gid); perr == nil {
		res.GroupID = u
	}

	known := r.ClientVersion != version.Unknown
	if !res.NewGroup {
		newLast := last
		if known {
			if _, ok := version.Parse(last); !ok || version.Newer(r.ClientVersion, last) {
				newLast = r.ClientVersion // a version the policy admitted; "unknown" never moves it
			}
		}
		newStatus, regressed := status, false
		if status == "resolved" && resolvedIn != nil && version.Reopens(r.ClientVersion, *resolvedIn, inclusive) {
			// A qualifying report is a vote, not a verdict: the group reopens when enough distinct players
			// have cast one since it was resolved.
			if _, err := tx.Exec(ctx, `INSERT INTO crash_regression_vote (group_id, player_hmac) VALUES ($1::uuid, $2)
				ON CONFLICT DO NOTHING`, gid, w.PlayerHMAC); err != nil {
				return res, fmt.Errorf("regression vote: %w", err)
			}
			var votes int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM crash_regression_vote WHERE group_id = $1::uuid`, gid).Scan(&votes); err != nil {
				return res, fmt.Errorf("count regression votes: %w", err)
			}
			if votes >= w.RegressionMinPlayers {
				newStatus, regressed = "open", true
				if _, err := tx.Exec(ctx, `DELETE FROM crash_regression_vote WHERE group_id = $1::uuid`, gid); err != nil {
					return res, fmt.Errorf("clear regression votes: %w", err)
				}
			}
		}
		reg := 0
		if regressed {
			reg = 1
		}
		if _, err := tx.Exec(ctx, `
			UPDATE crash_group SET last_seen = $2, count = count + 1, last_version = $3, status = $4,
				regressed = CASE WHEN $5::boolean THEN true ELSE regressed END,
				regression_count = regression_count + $6, updated_at = $2
			WHERE id = $1`, gid, w.Now, newLast, newStatus, regressed, reg); err != nil {
			return res, fmt.Errorf("update group: %w", err)
		}
		res.Regressed = regressed
	}

	// A group keeps at most GroupLogCap logs. At the cap the oldest log of the group is given up (its report
	// stays) so the newest is always kept: the alternative lets the first ten uploads, hostile or not,
	// decide which logs a group has for good.
	if w.LogStored {
		var logged int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM crash_event WHERE group_id = $1::uuid AND log_stored`, gid).Scan(&logged); err != nil {
			return res, fmt.Errorf("count group logs: %w", err)
		}
		for ; logged >= w.GroupLogCap; logged-- {
			var oldest string
			err := tx.QueryRow(ctx, `UPDATE crash_event SET log_stored = false WHERE id = (
					SELECT id FROM crash_event WHERE group_id = $1::uuid AND log_stored ORDER BY received_at ASC, id ASC LIMIT 1)
				RETURNING id::text`, gid).Scan(&oldest)
			if errors.Is(err, pgx.ErrNoRows) {
				break
			}
			if err != nil {
				return res, fmt.Errorf("give up the oldest log: %w", err)
			}
			if u, perr := uuid.Parse(oldest); perr == nil {
				res.TrimmedLog = append(res.TrimmedLog, u)
			}
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO crash_event (id, group_id, received_at, kind, client_version, release_id, os, gpu, player_hmac,
			report, report_bytes, log_stored, log_bytes, log_sha256, log_volume)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11, $12, $13, $14, NULLIF($15, ''))`,
		w.EventID.String(), gid, w.Now, r.Kind, r.ClientVersion, r.ReleaseID, r.OS, r.GPU, w.PlayerHMAC,
		string(w.ReportJSON), len(w.ReportJSON), w.LogStored, w.LogBytes, w.LogSHA256, w.LogVolume); err != nil {
		return res, fmt.Errorf("insert event: %w", err)
	}

	// Trim, in two passes. First one player's share: nobody holds more than PerPlayerCap events in a group,
	// so a few anonymous accounts cannot push everyone else's reports out. Then the group's total: the
	// oldest KeepFirst events are kept (the first reports are the best evidence of how a bug began) along
	// with the newest, and the middle goes.
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM crash_event WHERE id IN (
			SELECT id FROM (SELECT id, row_number() OVER (ORDER BY received_at DESC, id DESC) AS rn
				FROM crash_event WHERE group_id = $1::uuid AND player_hmac = $2) t WHERE rn > $3)
			RETURNING id::text, log_stored`, []any{gid, w.PlayerHMAC, w.PerPlayerCap}},
		{`DELETE FROM crash_event WHERE id IN (
			SELECT id FROM crash_event WHERE group_id = $1::uuid
				AND id NOT IN (SELECT id FROM crash_event WHERE group_id = $1::uuid ORDER BY received_at ASC, id ASC LIMIT $2)
			ORDER BY received_at DESC, id DESC OFFSET $3)
			RETURNING id::text, log_stored`, []any{gid, w.KeepFirst, w.GroupEventCap - w.KeepFirst}},
	} {
		rows, err := tx.Query(ctx, q.sql, q.args...)
		if err != nil {
			return res, fmt.Errorf("trim events: %w", err)
		}
		for rows.Next() {
			var id string
			var had bool
			if err := rows.Scan(&id, &had); err != nil {
				rows.Close()
				return res, err
			}
			if u, perr := uuid.Parse(id); perr == nil && had {
				res.TrimmedLog = append(res.TrimmedLog, u)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, err
		}
	}
	// The event just stored may itself have been the one trimmed (a player over their share).
	for _, id := range res.TrimmedLog {
		if id == w.EventID {
			res.LogDropped = true
		}
	}

	for _, dim := range []struct{ name, value string }{
		{"os", ingest.OSBucket(r.OS)},
		{"gpu", clip(r.GPU, 64)},
		{"version", r.ClientVersion},
	} {
		v := dim.value
		if v == "" {
			v = "unknown"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO crash_group_dim (group_id, dim, value, count)
			SELECT $1::uuid, $2::text,
				CASE WHEN EXISTS (SELECT 1 FROM crash_group_dim WHERE group_id = $1::uuid AND dim = $2::text AND value = $3::text)
				       OR (SELECT count(*) FROM crash_group_dim WHERE group_id = $1::uuid AND dim = $2::text) < $4::int
				     THEN $3::text ELSE 'other' END, 1
			ON CONFLICT (group_id, dim, value) DO UPDATE SET count = crash_group_dim.count + 1`,
			gid, dim.name, v, MaxDimValues); err != nil {
			return res, fmt.Errorf("breakdown: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO crash_group_daily (group_id, day, count)
		VALUES ($1, ($2::timestamptz AT TIME ZONE 'UTC')::date, 1)
		ON CONFLICT (group_id, day) DO UPDATE SET count = crash_group_daily.count + 1`, gid, w.Now); err != nil {
		return res, fmt.Errorf("daily count: %w", err)
	}
	rv := r.ClientVersion
	if rv == version.Unknown {
		rv = version.Other
	}
	if err := rollup(ctx, tx, w.Now, rv, ingest.OSBucket(r.OS), ingest.GPUVendor(r.GPU), delta{Crashes: 1}); err != nil {
		return res, err
	}
	if err := tx.Commit(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// title is the one-line label of a group: the first line of the message, or the type when there is none.
func title(r *ingest.CrashReport) string {
	line := r.Message
	for i := 0; i < len(line); i++ {
		if line[i] == '\n' || line[i] == '\r' {
			line = line[:i]
			break
		}
	}
	if line == "" {
		line = r.Type
	}
	return clip(line, 200)
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
