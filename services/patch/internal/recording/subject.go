// A player's export and the retention of the recording tables' history
// (design/41-player-data-rights.md).
//
// The export lists what Patch holds about one player: the recordings they uploaded or are a
// member of (metadata and ids, never the bytes: a player downloads their own recordings by id on
// the player routes), the reports they filed, their daily upload counters, and the moderation
// history of the recordings they uploaded (what was done and when; the staff account is
// withheld). The erasure is ErasePlayer.
package recording

import (
	"context"
	"fmt"
	"time"
)

// subjectRowCap bounds one export section; a section that reaches it is reported truncated.
const subjectRowCap = 10000

// PlayerRecording is one recording in a player's export.
type PlayerRecording struct {
	ID         string    `json:"id"`
	Role       string    `json:"role"` // uploader | participant
	Kind       string    `json:"kind"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	Meta       any       `json:"meta"`
	Tags       []string  `json:"tags"`
	Origin     string    `json:"origin"`
	Visibility string    `json:"visibility"`
	Hidden     bool      `json:"hidden"`
	CreatedAt  time.Time `json:"created_at"`
}

// PlayerReport is one report the player filed.
type PlayerReport struct {
	RecordingID string     `json:"recording_id"`
	Reason      string     `json:"reason"`
	Note        string     `json:"note"`
	CreatedAt   time.Time  `json:"created_at"`
	ResolvedAt  *time.Time `json:"resolved_at"`
}

// PlayerQuotaDay is one day's upload counter.
type PlayerQuotaDay struct {
	Day     string `json:"day"`
	Uploads int    `json:"uploads"`
	Bytes   int64  `json:"bytes"`
}

// PlayerModeration is one staff action on a recording the player uploaded.
type PlayerModeration struct {
	RecordingID string    `json:"recording_id"`
	Action      string    `json:"action"`
	Note        string    `json:"note"`
	CreatedAt   time.Time `json:"created_at"`
}

// PlayerExport is the player's section.
type PlayerExport struct {
	Recordings   []PlayerRecording  `json:"recordings"`
	ReportsFiled []PlayerReport     `json:"reports_filed"`
	UploadQuota  []PlayerQuotaDay   `json:"upload_quota"`
	Moderation   []PlayerModeration `json:"moderation"`
	Truncated    map[string]bool    `json:"-"`
}

// ExportPlayer reads everything Patch holds about player, newest first.
func (r *Repo) ExportPlayer(ctx context.Context, player string) (PlayerExport, error) {
	out := PlayerExport{Recordings: []PlayerRecording{}, ReportsFiled: []PlayerReport{}, UploadQuota: []PlayerQuotaDay{},
		Moderation: []PlayerModeration{}, Truncated: map[string]bool{}}

	rows, err := r.pool.Query(ctx, `
		SELECT r.recording_id, CASE WHEN r.uploader = $1 THEN 'uploader' ELSE 'participant' END,
		       r.kind, r.byte_size, r.sha256, r.meta, r.tags, r.origin, r.visibility, r.hidden, r.created_at
		  FROM recording r
		 WHERE r.uploader = $1 OR EXISTS (SELECT 1 FROM recording_player p WHERE p.recording_id = r.recording_id AND p.player_id = $1)
		 ORDER BY r.created_at DESC LIMIT $2`, player, subjectRowCap+1)
	if err != nil {
		return PlayerExport{}, fmt.Errorf("recording: export recordings: %w", err)
	}
	for rows.Next() {
		var x PlayerRecording
		if err := rows.Scan(&x.ID, &x.Role, &x.Kind, &x.Size, &x.SHA256, &x.Meta, &x.Tags, &x.Origin, &x.Visibility, &x.Hidden, &x.CreatedAt); err != nil {
			rows.Close()
			return PlayerExport{}, fmt.Errorf("recording: export recordings: %w", err)
		}
		x.CreatedAt = x.CreatedAt.UTC()
		if x.Tags == nil {
			x.Tags = []string{}
		}
		out.Recordings = append(out.Recordings, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PlayerExport{}, fmt.Errorf("recording: export recordings: %w", err)
	}
	if len(out.Recordings) > subjectRowCap {
		out.Recordings, out.Truncated["recordings"] = out.Recordings[:subjectRowCap], true
	}

	rows, err = r.pool.Query(ctx, `SELECT recording_id, reason, note, created_at, resolved_at FROM recording_report
		WHERE reporter = $1 ORDER BY created_at DESC LIMIT $2`, player, subjectRowCap+1)
	if err != nil {
		return PlayerExport{}, fmt.Errorf("recording: export reports: %w", err)
	}
	for rows.Next() {
		var x PlayerReport
		if err := rows.Scan(&x.RecordingID, &x.Reason, &x.Note, &x.CreatedAt, &x.ResolvedAt); err != nil {
			rows.Close()
			return PlayerExport{}, fmt.Errorf("recording: export reports: %w", err)
		}
		x.CreatedAt = x.CreatedAt.UTC()
		if x.ResolvedAt != nil {
			t := x.ResolvedAt.UTC()
			x.ResolvedAt = &t
		}
		out.ReportsFiled = append(out.ReportsFiled, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PlayerExport{}, fmt.Errorf("recording: export reports: %w", err)
	}
	if len(out.ReportsFiled) > subjectRowCap {
		out.ReportsFiled, out.Truncated["reports_filed"] = out.ReportsFiled[:subjectRowCap], true
	}

	rows, err = r.pool.Query(ctx, `SELECT day::text, uploads, bytes FROM recording_upload_quota
		WHERE player_id = $1 ORDER BY day DESC LIMIT $2`, player, subjectRowCap)
	if err != nil {
		return PlayerExport{}, fmt.Errorf("recording: export quota: %w", err)
	}
	for rows.Next() {
		var x PlayerQuotaDay
		if err := rows.Scan(&x.Day, &x.Uploads, &x.Bytes); err != nil {
			rows.Close()
			return PlayerExport{}, fmt.Errorf("recording: export quota: %w", err)
		}
		out.UploadQuota = append(out.UploadQuota, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PlayerExport{}, fmt.Errorf("recording: export quota: %w", err)
	}

	rows, err = r.pool.Query(ctx, `
		SELECT l.recording_id, l.action, l.note, l.created_at FROM recording_moderation_log l
		  JOIN recording r ON r.recording_id = l.recording_id
		 WHERE r.uploader = $1 ORDER BY l.created_at DESC LIMIT $2`, player, subjectRowCap)
	if err != nil {
		return PlayerExport{}, fmt.Errorf("recording: export moderation: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var x PlayerModeration
		if err := rows.Scan(&x.RecordingID, &x.Action, &x.Note, &x.CreatedAt); err != nil {
			return PlayerExport{}, fmt.Errorf("recording: export moderation: %w", err)
		}
		x.CreatedAt = x.CreatedAt.UTC()
		out.Moderation = append(out.Moderation, x)
	}
	return out, rows.Err()
}

// HistoryRetention is how long the recording tables' history rows are kept. Zero keeps.
type HistoryRetention struct {
	ResolvedReports time.Duration // PATCH_RETENTION_RESOLVED_REPORTS
	UploadQuota     time.Duration // PATCH_RETENTION_UPLOAD_QUOTA
	ModerationLog   time.Duration // PATCH_RETENTION_MODERATION_LOG
}

// PruneHistory deletes, at most limit rows per table, resolved reports, past days' upload
// counters and moderation log rows older than their period. An unresolved report is never
// pruned here: it is open work, and it goes with its recording.
func (r *Repo) PruneHistory(ctx context.Context, h HistoryRetention, now time.Time, limit int) (map[string]int64, error) {
	out := map[string]int64{}
	steps := []struct {
		name string
		keep time.Duration
		sql  string
	}{
		{"recording_report", h.ResolvedReports, `DELETE FROM recording_report WHERE ctid IN (
			SELECT ctid FROM recording_report WHERE resolved_at IS NOT NULL AND resolved_at < $1 LIMIT $2)`},
		// Only past days: today's row is the live counter.
		{"recording_upload_quota", h.UploadQuota, `DELETE FROM recording_upload_quota WHERE ctid IN (
			SELECT ctid FROM recording_upload_quota
			 WHERE day < ($1 AT TIME ZONE 'utc')::date AND day < (now() AT TIME ZONE 'utc')::date LIMIT $2)`},
		{"recording_moderation_log", h.ModerationLog, `DELETE FROM recording_moderation_log WHERE log_id IN (
			SELECT log_id FROM recording_moderation_log WHERE created_at < $1 ORDER BY log_id LIMIT $2)`},
	}
	for _, s := range steps {
		if s.keep <= 0 {
			continue
		}
		tag, err := r.pool.Exec(ctx, s.sql, now.Add(-s.keep), limit)
		if err != nil {
			return out, fmt.Errorf("recording: prune %s: %w", s.name, err)
		}
		out[s.name] = tag.RowsAffected()
	}
	return out, nil
}

// PruneHistoryExclusive is PruneHistory under SweepLockKey: of several copies of Patch one prunes
// at a time, and the others skip (ran false) and remove nothing.
func (r *Repo) PruneHistoryExclusive(ctx context.Context, h HistoryRetention, now time.Time, limit int) (out map[string]int64, ran bool, err error) {
	var perr error
	ran, err = r.TryExclusive(ctx, SweepLockKey, func(ctx context.Context) { out, perr = r.PruneHistory(ctx, h, now, limit) })
	if err != nil {
		return nil, false, err
	}
	return out, ran, perr
}

// SweepLockKey is the advisory lock one sweep pass holds, so that of several copies of Patch one
// sweeps at a time. It is "ptsweep" in ASCII. Advisory locks are per database; this is the
// recordings database's.
const SweepLockKey int64 = 0x7074737765657000

// TryExclusive runs fn while holding the transaction-scoped advisory lock key, or returns false
// without running it when another session holds it. fn's own queries use other connections.
func (r *Repo) TryExclusive(ctx context.Context, key int64, fn func(context.Context)) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("recording: exclusive: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, key).Scan(&locked); err != nil {
		return false, fmt.Errorf("recording: exclusive: take the lock: %w", err)
	}
	if !locked {
		return false, nil
	}
	fn(ctx)
	return true, nil
}
