// The parts of the index that exist because a player can upload: the daily quota, the
// visibility a player may ask for, reports, the moderation queue and its actions, the erase
// hook and the retention sweep. They are in their own file so the original repository, which a
// game server's route still uses unchanged, stays readable.
package recording

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Removed is a row a delete took out: its digest, so the caller can drop the bytes when
// nothing else names them.
type Removed struct {
	ID  string
	SHA string
}

// GetVisible returns the recording only if the player may report it: staff have not hidden it
// and either the player is in it, or it is a public player recording. A game server's recording
// is listed to everybody but reportable only by its participants: an open report exempts a
// recording from the retention sweep, and a stranger must not be able to keep one alive by
// reporting something they never saw.
func (r *Repo) GetVisible(ctx context.Context, id, player string) (Recording, error) {
	out, err := scanRecording(r.pool.QueryRow(ctx, `
		SELECT `+prefixed("r.")+`
		FROM recording r
		WHERE r.recording_id = $1 AND NOT r.hidden
		  AND ((r.visibility = 'public' AND r.origin = 'player')
		       OR EXISTS (SELECT 1 FROM recording_player p WHERE p.recording_id = r.recording_id AND p.player_id = $2))`,
		id, player))
	if errors.Is(err, pgx.ErrNoRows) {
		return Recording{}, ErrNotFound
	}
	if err != nil {
		return Recording{}, fmt.Errorf("recording: get visible: %w", err)
	}
	return out, nil
}

// ReserveQuota takes one upload of size bytes from the player's allowance for today (UTC).
// It reports whether the allowance had room and the day it charged, which ReleaseQuota needs so
// a refund after midnight does not land on the wrong day. It is one statement, so two
// concurrent uploads cannot both squeeze under the limit.
func (r *Repo) ReserveQuota(ctx context.Context, player string, size int64, maxUploads int, maxBytes int64) (ok bool, day string, err error) {
	if maxUploads < 1 || size <= 0 || size > maxBytes {
		return false, "", nil
	}
	err = r.pool.QueryRow(ctx, `
		INSERT INTO recording_upload_quota AS q (player_id, day, uploads, bytes)
		VALUES ($1, (now() AT TIME ZONE 'utc')::date, 1, $2)
		ON CONFLICT (player_id, day) DO UPDATE
		   SET uploads = q.uploads + 1, bytes = q.bytes + $2
		 WHERE q.uploads < $3 AND q.bytes + $2 <= $4
		RETURNING day::text`, player, size, maxUploads, maxBytes).Scan(&day)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("recording: reserve quota: %w", err)
	}
	return true, day, nil
}

// ReleaseQuota gives back what ReserveQuota took, for an upload that did not store anything.
func (r *Repo) ReleaseQuota(ctx context.Context, player, day string, size int64) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE recording_upload_quota
		   SET uploads = GREATEST(uploads - 1, 0), bytes = GREATEST(bytes - $3, 0)
		 WHERE player_id = $1 AND day = $2::date`, player, day, size)
	if err != nil {
		return fmt.Errorf("recording: release quota: %w", err)
	}
	return nil
}

// StoredBytes is the total size of the distinct blobs the index names: what the disk cap is
// measured against.
func (r *Repo) StoredBytes(ctx context.Context) (int64, error) {
	var n int64
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(b), 0)::bigint
		  FROM (SELECT DISTINCT ON (sha256) byte_size AS b FROM recording ORDER BY sha256) x`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("recording: stored bytes: %w", err)
	}
	return n, nil
}

// SetVisibility changes the visibility of a recording its uploader owns. Asking for
// public_pending is allowed only from participants; asking for participants withdraws a
// pending or public one. A recording that staff hid, or that the caller did not upload, is
// ErrNotFound.
func (r *Repo) SetVisibility(ctx context.Context, id, uploader, visibility string) (Recording, error) {
	if err := ValidateVisibilityRequest(visibility); err != nil {
		return Recording{}, err
	}
	from := "visibility = 'participants'"
	if visibility == VisibilityParticipants {
		from = "visibility <> 'participants'"
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE recording SET visibility = $3
		 WHERE recording_id = $1 AND uploader = $2 AND NOT hidden AND `+from, id, uploader, visibility)
	if err != nil {
		return Recording{}, fmt.Errorf("recording: set visibility: %w", err)
	}
	out, err := r.Get(ctx, id)
	if err != nil {
		return Recording{}, err
	}
	if out.Uploader != uploader || out.Hidden {
		return Recording{}, ErrNotFound
	}
	return out, nil
}

// ErrReportLimit is returned by AddReportWithin when the reporter has already filed the most
// reports the window allows.
var ErrReportLimit = errors.New("recording: report limit reached")

// AddReport records that reporter reported a recording. A second report by the same player is
// a no-op that reports created=false. A recording that does not exist is ErrNotFound.
func (r *Repo) AddReport(ctx context.Context, id, reporter, reason, note string) (bool, error) {
	return r.AddReportWithin(ctx, id, reporter, reason, note, 0, time.Time{})
}

// AddReportWithin is AddReport that first refuses, with ErrReportLimit, a reporter who has filed
// limit or more reports since since (0 = no limit). The count and the insert happen under a lock
// on the reporter, so concurrent requests, on any copy of Patch, cannot each find room under the
// limit and all insert (design/38-replica-audit.md, the patch section).
func (r *Repo) AddReportWithin(ctx context.Context, id, reporter, reason, note string, limit int, since time.Time) (bool, error) {
	if !ValidReason(reason) {
		return false, ErrInvalidReason
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("recording: add report: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if limit > 0 {
		// The lock in a statement of its own, so the count's snapshot is taken after it and sees
		// every report a request that held the lock before this one committed.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('patch.report/' || $1, 0))`,
			reporter); err != nil {
			return false, fmt.Errorf("recording: add report: lock: %w", err)
		}
		var n int
		if err := tx.QueryRow(ctx,
			`SELECT count(*)::int FROM recording_report WHERE reporter = $1 AND created_at >= $2`,
			reporter, since).Scan(&n); err != nil {
			return false, fmt.Errorf("recording: add report: count: %w", err)
		}
		if n >= limit {
			return false, ErrReportLimit
		}
	}
	// At most MaxOpenReports unresolved reports are kept per recording: the count staff see and
	// the retention exemption they cause are both bounded. Later reports are accepted and dropped.
	tag, err := tx.Exec(ctx, `
		INSERT INTO recording_report (recording_id, reporter, reason, note)
		SELECT $1, $2, $3, $4
		WHERE (SELECT count(*) FROM recording_report WHERE recording_id = $1 AND resolved_at IS NULL) < $5
		ON CONFLICT (recording_id, reporter) DO NOTHING`, id, reporter, reason, note, MaxOpenReports)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23503" {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("recording: add report: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("recording: add report: commit: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ReportsSince counts the reports reporter filed at or after since: the report route's own
// daily budget.
func (r *Repo) ReportsSince(ctx context.Context, reporter string, since time.Time) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx,
		`SELECT count(*)::int FROM recording_report WHERE reporter = $1 AND created_at >= $2`,
		reporter, since).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("recording: count reports: %w", err)
	}
	return n, nil
}

// ErasePlayer removes everything a player's uploads and participation left behind: their
// uploaded recordings, their membership of other recordings (and any recording that leaves
// without a member), their reports and their quota rows. It is idempotent. The returned rows
// name the digests whose bytes the caller should drop when nothing else names them.
func (r *Repo) ErasePlayer(ctx context.Context, player string) (removed []Removed, memberships int, err error) {
	removed, memberships, _, err = r.ErasePlayerCounted(ctx, player)
	return removed, memberships, err
}

// ErasePlayerCounted is ErasePlayer that also says how many reports and upload-counter rows it
// deleted, by table, for an erasure's audit record.
func (r *Repo) ErasePlayerCounted(ctx context.Context, player string) (removed []Removed, memberships int, rows map[string]int64, err error) {
	rows = map[string]int64{}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("recording: erase: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	collect := func(rows pgx.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var x Removed
			if err := rows.Scan(&x.ID, &x.SHA); err != nil {
				return err
			}
			removed = append(removed, x)
		}
		return rows.Err()
	}

	uploads, err := tx.Query(ctx, `DELETE FROM recording WHERE uploader = $1 RETURNING recording_id, sha256`, player)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("recording: erase uploads: %w", err)
	}
	if err := collect(uploads); err != nil {
		return nil, 0, nil, fmt.Errorf("recording: erase uploads: %w", err)
	}

	var affected []string
	mrows, err := tx.Query(ctx, `DELETE FROM recording_player WHERE player_id = $1 RETURNING recording_id`, player)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("recording: erase memberships: %w", err)
	}
	for mrows.Next() {
		var id string
		if err := mrows.Scan(&id); err != nil {
			mrows.Close()
			return nil, 0, nil, fmt.Errorf("recording: erase memberships: %w", err)
		}
		affected = append(affected, id)
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, 0, nil, fmt.Errorf("recording: erase memberships: %w", err)
	}
	memberships = len(affected)

	if len(affected) > 0 {
		orphans, err := tx.Query(ctx, `
			DELETE FROM recording r
			 WHERE r.recording_id = ANY($1::text[])
			   AND NOT EXISTS (SELECT 1 FROM recording_player p WHERE p.recording_id = r.recording_id)
			RETURNING r.recording_id, r.sha256`, affected)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("recording: erase orphans: %w", err)
		}
		if err := collect(orphans); err != nil {
			return nil, 0, nil, fmt.Errorf("recording: erase orphans: %w", err)
		}
	}

	for _, q := range []struct{ table, sql string }{
		{"recording_report", `DELETE FROM recording_report WHERE reporter = $1`},
		{"recording_upload_quota", `DELETE FROM recording_upload_quota WHERE player_id = $1`},
	} {
		tag, err := tx.Exec(ctx, q.sql, player)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("recording: erase: %w", err)
		}
		rows[q.table] = tag.RowsAffected()
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, nil, fmt.Errorf("recording: erase: commit: %w", err)
	}
	return removed, memberships, rows, nil
}

// SnapshotLockKey is the advisory lock that orders a retention-sweep batch against curation
// snapshot writes. A snapshot write holds it shared for its transaction and a sweep batch takes
// it exclusively before its delete, so the delete always sees every snapshot committed before
// it and a snapshot computed after it never names what it deleted. It is "recsnap" in ASCII;
// advisory locks are per database, and this is Patch's own.
const SnapshotLockKey int64 = 0x72656373_6e6170

// SweepExpired deletes up to limit recordings older than cutoff, oldest first. It spares a
// pinned recording, one with an unresolved report, any id in protected (the ones a curated
// list names) and any id a stored curation snapshot names. It is safe to run on several
// replicas at once: rows another sweep holds are skipped.
//
// The snapshot check is made here, in the statement, rather than only through protected,
// because protected is this copy's cached view: another copy may have written a snapshot since,
// possibly from rules this copy does not have yet (design/38-replica-audit.md, risk 3). Whatever
// any copy has committed when the delete runs is spared, and SnapshotLockKey keeps a snapshot
// that is being written at that moment from slipping between the check and the delete.
//
// playerCutoff and serverCutoff are separate because the two origins have separate retention: a
// nil cutoff means that origin is never swept. An unresolved report spares a recording for at
// most ReportExemption from the report; after that the exemption lapses unless staff act.
func (r *Repo) SweepExpired(ctx context.Context, playerCutoff, serverCutoff *time.Time, protected []string, limit int) ([]Removed, error) {
	if protected == nil {
		protected = []string{}
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("recording: sweep: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// Its own statement, so the delete's snapshot is taken after every snapshot writer that
	// held the lock has committed.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, SnapshotLockKey); err != nil {
		return nil, fmt.Errorf("recording: sweep: lock: %w", err)
	}
	rows, err := tx.Query(ctx, `
		DELETE FROM recording
		 WHERE recording_id IN (
		       SELECT r.recording_id FROM recording r
		        WHERE ((r.origin = 'player' AND $1::timestamptz IS NOT NULL AND r.created_at < $1)
		            OR (r.origin = 'server' AND $4::timestamptz IS NOT NULL AND r.created_at < $4))
		          AND NOT r.pinned
		          AND NOT EXISTS (SELECT 1 FROM recording_report q
		                           WHERE q.recording_id = r.recording_id AND q.resolved_at IS NULL
		                             AND q.created_at > now() - make_interval(secs => $5))
		          AND r.recording_id <> ALL($2::text[])
		          AND NOT EXISTS (SELECT 1 FROM curation_snapshot c
		                           WHERE r.recording_id = ANY(c.recording_ids))
		        ORDER BY r.created_at
		        LIMIT $3
		          FOR UPDATE OF r SKIP LOCKED)
		RETURNING recording_id, sha256`, playerCutoff, protected, limit, serverCutoff, ReportExemption.Seconds())
	if err != nil {
		return nil, fmt.Errorf("recording: sweep: %w", err)
	}
	var out []Removed
	for rows.Next() {
		var x Removed
		if err := rows.Scan(&x.ID, &x.SHA); err != nil {
			rows.Close()
			return nil, fmt.Errorf("recording: sweep: %w", err)
		}
		out = append(out, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recording: sweep: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("recording: sweep: commit: %w", err)
	}
	return out, nil
}

// VolumeUsage returns the recording volume's size as the last orphan walk measured it and when
// that walk ran. found is false before any walk has been recorded.
func (r *Repo) VolumeUsage(ctx context.Context) (bytes int64, walkedAt time.Time, found bool, err error) {
	err = r.pool.QueryRow(ctx, `SELECT disk_bytes, walked_at FROM recording_volume`).Scan(&bytes, &walkedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, time.Time{}, false, nil
	}
	if err != nil {
		return 0, time.Time{}, false, fmt.Errorf("recording: read volume usage: %w", err)
	}
	return bytes, walkedAt, true, nil
}

// RecordVolumeUsage stores what an orphan walk measured, for the copies that did not walk.
func (r *Repo) RecordVolumeUsage(ctx context.Context, bytes int64, walkedAt time.Time) error {
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO recording_volume (id, disk_bytes, walked_at) VALUES (true, $1, $2)
		ON CONFLICT (id) DO UPDATE SET disk_bytes = EXCLUDED.disk_bytes, walked_at = EXCLUDED.walked_at`,
		bytes, walkedAt); err != nil {
		return fmt.Errorf("recording: record volume usage: %w", err)
	}
	return nil
}

// CheckInCopy records that copyID has the recording volume mounted and is running, and forgets
// copies not seen for a day.
func (r *Repo) CheckInCopy(ctx context.Context, copyID string) error {
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO recording_copy (copy_id, seen_at) VALUES ($1, now())
		ON CONFLICT (copy_id) DO UPDATE SET seen_at = EXCLUDED.seen_at`, copyID); err != nil {
		return fmt.Errorf("recording: check in copy: %w", err)
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM recording_copy WHERE seen_at < now() - interval '1 day'`); err != nil {
		return fmt.Errorf("recording: forget old copies: %w", err)
	}
	return nil
}

// LiveCopies returns the copies other than self that checked in within ttl.
func (r *Repo) LiveCopies(ctx context.Context, self string, ttl time.Duration) ([]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT copy_id FROM recording_copy
		 WHERE copy_id <> $1 AND seen_at > now() - make_interval(secs => $2::float8)
		 ORDER BY copy_id`, self, ttl.Seconds())
	if err != nil {
		return nil, fmt.Errorf("recording: list copies: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("recording: list copies: %w", err)
	}
	return ids, nil
}

// ForgetCopy removes copyID's row, at shutdown, so the other copies stop looking for its marker.
func (r *Repo) ForgetCopy(ctx context.Context, copyID string) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM recording_copy WHERE copy_id = $1`, copyID); err != nil {
		return fmt.Errorf("recording: forget copy: %w", err)
	}
	return nil
}

// Stats is the gauge set the sweeper publishes.
type Stats struct {
	Recordings  int64
	Bytes       int64
	OpenReports int64 // recordings with at least one unresolved report
	Pending     int64 // recordings waiting for approval
}

// Stats reads the counts behind the storage gauges.
func (r *Repo) Stats(ctx context.Context) (Stats, error) {
	var s Stats
	err := r.pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM recording),
		       (SELECT COALESCE(SUM(b), 0)::bigint FROM (SELECT DISTINCT ON (sha256) byte_size AS b FROM recording ORDER BY sha256) x),
		       (SELECT count(DISTINCT recording_id) FROM recording_report WHERE resolved_at IS NULL),
		       (SELECT count(*) FROM recording WHERE visibility = 'public_pending' AND NOT hidden)`).
		Scan(&s.Recordings, &s.Bytes, &s.OpenReports, &s.Pending)
	if err != nil {
		return Stats{}, fmt.Errorf("recording: stats: %w", err)
	}
	return s, nil
}

// ModerationRow is one recording as the moderation queue shows it. It carries no bytes and no
// meta: the detail view adds the meta, and both are plain data for a staff screen to render as
// text.
type ModerationRow struct {
	ID          string         `json:"id"`
	Kind        string         `json:"kind"`
	Size        int64          `json:"size"`
	SHA256      string         `json:"sha256"`
	Origin      string         `json:"origin"`
	Uploader    string         `json:"uploader,omitempty"`
	ReleaseID   int64          `json:"release_id,omitempty"`
	Visibility  string         `json:"visibility"`
	Hidden      bool           `json:"hidden"`
	Pinned      bool           `json:"pinned"`
	Tags        []string       `json:"tags"`
	Players     int            `json:"players"`
	OpenReports int            `json:"open_reports"`
	Reasons     map[string]int `json:"report_reasons"`
	CreatedAt   time.Time      `json:"created_at"`
	ModeratedBy string         `json:"moderated_by,omitempty"`
	ModeratedAt *time.Time     `json:"moderated_at,omitempty"`
}

// QueueFilter selects moderation rows.
type QueueFilter struct {
	// State is "needs_review" (reported or waiting for approval, the default), "reported",
	// "pending", "hidden" or "all".
	State    string
	Origin   string // "", "server" or "player"
	Uploader string // "" or one player id
	Limit    int
	Offset   int
}

// QueueStates are the values QueueFilter.State accepts.
var QueueStates = []string{"needs_review", "reported", "pending", "hidden", "all"}

const moderationSelect = `
	SELECT r.recording_id, r.kind, r.byte_size, r.sha256, r.origin, COALESCE(r.uploader, ''),
	       COALESCE(r.release_id, 0), r.visibility, r.hidden, r.pinned, r.tags, r.created_at,
	       (SELECT count(*)::int FROM recording_player p WHERE p.recording_id = r.recording_id),
	       rep.open, rep.reasons, COALESCE(r.moderated_by, ''), r.moderated_at
	  FROM recording r
	  CROSS JOIN LATERAL (
	       SELECT count(*)::int AS open, max(q.created_at) AS last,
	              COALESCE((SELECT jsonb_object_agg(z.reason, z.n)
	                          FROM (SELECT reason, count(*)::int AS n FROM recording_report
	                                 WHERE recording_id = r.recording_id AND resolved_at IS NULL
	                                 GROUP BY reason) z), '{}'::jsonb) AS reasons
	         FROM recording_report q
	        WHERE q.recording_id = r.recording_id AND q.resolved_at IS NULL) rep`

func scanModeration(row pgx.Row) (ModerationRow, error) {
	var (
		m       ModerationRow
		reasons []byte
	)
	if err := row.Scan(&m.ID, &m.Kind, &m.Size, &m.SHA256, &m.Origin, &m.Uploader, &m.ReleaseID,
		&m.Visibility, &m.Hidden, &m.Pinned, &m.Tags, &m.CreatedAt, &m.Players, &m.OpenReports,
		&reasons, &m.ModeratedBy, &m.ModeratedAt); err != nil {
		return ModerationRow{}, err
	}
	m.Reasons = map[string]int{}
	if len(reasons) > 0 {
		_ = json.Unmarshal(reasons, &m.Reasons)
	}
	if m.Tags == nil {
		m.Tags = []string{}
	}
	return m, nil
}

// Queue lists recordings for staff, the ones needing a decision first.
func (r *Repo) Queue(ctx context.Context, f QueueFilter) ([]ModerationRow, error) {
	where := "true"
	switch f.State {
	case "", "needs_review":
		where = "(rep.open > 0 OR (r.visibility = 'public_pending' AND NOT r.hidden))"
	case "reported":
		where = "rep.open > 0"
	case "pending":
		where = "r.visibility = 'public_pending'"
	case "hidden":
		where = "r.hidden"
	case "all":
	default:
		return nil, fmt.Errorf("recording: unknown queue state %q", f.State)
	}
	args := []any{f.Limit, f.Offset}
	if f.Origin != "" {
		args = append(args, f.Origin)
		where += fmt.Sprintf(" AND r.origin = $%d", len(args))
	}
	if f.Uploader != "" {
		args = append(args, f.Uploader)
		where += fmt.Sprintf(" AND r.uploader = $%d", len(args))
	}
	rows, err := r.pool.Query(ctx, moderationSelect+`
	 WHERE `+where+`
	 ORDER BY GREATEST(r.created_at, COALESCE(rep.last, r.created_at)) DESC, r.recording_id
	 LIMIT $1 OFFSET $2`, args...)
	if err != nil {
		return nil, fmt.Errorf("recording: queue: %w", err)
	}
	defer rows.Close()
	out := make([]ModerationRow, 0, 16)
	for rows.Next() {
		m, err := scanModeration(rows)
		if err != nil {
			return nil, fmt.Errorf("recording: queue: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ReportRow is one report as staff see it.
type ReportRow struct {
	Reporter   string     `json:"reporter"`
	Reason     string     `json:"reason"`
	Note       string     `json:"note"`
	CreatedAt  time.Time  `json:"created_at"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	ResolvedBy string     `json:"resolved_by,omitempty"`
}

// LogRow is one moderation action.
type LogRow struct {
	Actor     string    `json:"actor"`
	Action    string    `json:"action"`
	Note      string    `json:"note"`
	CreatedAt time.Time `json:"created_at"`
}

// ModerationDetail is the row, its players, its meta, its reports and its history.
type ModerationDetail struct {
	ModerationRow
	Meta      json.RawMessage `json:"meta"`
	PlayerIDs []string        `json:"player_ids"`
	Reports   []ReportRow     `json:"reports"`
	History   []LogRow        `json:"history"`
}

// Detail returns one recording for staff, or ErrNotFound.
func (r *Repo) Detail(ctx context.Context, id string) (ModerationDetail, error) {
	row, err := scanModeration(r.pool.QueryRow(ctx, moderationSelect+` WHERE r.recording_id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return ModerationDetail{}, ErrNotFound
	}
	if err != nil {
		return ModerationDetail{}, fmt.Errorf("recording: detail: %w", err)
	}
	d := ModerationDetail{ModerationRow: row, Reports: []ReportRow{}, History: []LogRow{}}
	var meta []byte
	if err := r.pool.QueryRow(ctx, `SELECT meta FROM recording WHERE recording_id = $1`, id).Scan(&meta); err != nil {
		return ModerationDetail{}, fmt.Errorf("recording: detail meta: %w", err)
	}
	d.Meta = json.RawMessage(meta)
	if d.PlayerIDs, err = queryPlayers(ctx, r.pool, id); err != nil {
		return ModerationDetail{}, err
	}

	rr, err := r.pool.Query(ctx, `
		SELECT reporter, reason, note, created_at, resolved_at, COALESCE(resolved_by, '')
		  FROM recording_report WHERE recording_id = $1 ORDER BY created_at DESC LIMIT 200`, id)
	if err != nil {
		return ModerationDetail{}, fmt.Errorf("recording: detail reports: %w", err)
	}
	for rr.Next() {
		var x ReportRow
		if err := rr.Scan(&x.Reporter, &x.Reason, &x.Note, &x.CreatedAt, &x.ResolvedAt, &x.ResolvedBy); err != nil {
			rr.Close()
			return ModerationDetail{}, fmt.Errorf("recording: detail reports: %w", err)
		}
		d.Reports = append(d.Reports, x)
	}
	rr.Close()

	lr, err := r.pool.Query(ctx, `
		SELECT actor, action, note, created_at FROM recording_moderation_log
		 WHERE recording_id = $1 ORDER BY log_id DESC LIMIT 100`, id)
	if err != nil {
		return ModerationDetail{}, fmt.Errorf("recording: detail history: %w", err)
	}
	for lr.Next() {
		var x LogRow
		if err := lr.Scan(&x.Actor, &x.Action, &x.Note, &x.CreatedAt); err != nil {
			lr.Close()
			return ModerationDetail{}, fmt.Errorf("recording: detail history: %w", err)
		}
		d.History = append(d.History, x)
	}
	lr.Close()
	return d, nil
}

// Action is one staff decision.
type Action struct {
	Kind  string   // hide, unhide, approve, unpublish, dismiss
	Actor string   // the staff account (the token's sub)
	Note  string   // optional, at most MaxReportNote bytes
	Pin   bool     // approve: pin the recording against the retention sweep
	Tags  []string // approve: tags to add (staff-assigned, so they are not namespaced)
}

// Apply performs one decision in a transaction, writes the history row and returns the new
// state. The reports it makes moot (hide, approve, dismiss) are marked resolved by the actor.
// A recording that is not there is ErrNotFound.
func (r *Repo) Apply(ctx context.Context, id string, a Action) (ModerationRow, error) {
	if len(a.Note) > MaxReportNote {
		return ModerationRow{}, fmt.Errorf("note is longer than %d bytes", MaxReportNote)
	}
	if err := ValidateTags(a.Tags); err != nil {
		return ModerationRow{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return ModerationRow{}, fmt.Errorf("recording: apply: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var locked string
	if err := tx.QueryRow(ctx, `SELECT recording_id FROM recording WHERE recording_id = $1 FOR UPDATE`, id).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ModerationRow{}, ErrNotFound
		}
		return ModerationRow{}, fmt.Errorf("recording: apply: lock: %w", err)
	}

	set := ""
	resolve := false
	switch a.Kind {
	case "hide":
		set, resolve = "hidden = true", true
	case "unhide":
		set = "hidden = false"
	case "unpublish":
		set = "visibility = 'participants'"
	case "approve":
		set, resolve = "visibility = 'public', hidden = false, pinned = $3, tags = ARRAY(SELECT DISTINCT t FROM unnest(tags || $4::text[]) AS u(t) ORDER BY t)", true
	case "dismiss":
		resolve = true
	default:
		return ModerationRow{}, fmt.Errorf("recording: unknown action %q", a.Kind)
	}
	if set != "" {
		q := `UPDATE recording SET ` + set + `, moderated_by = $2, moderated_at = now() WHERE recording_id = $1`
		args := []any{id, a.Actor}
		if a.Kind == "approve" {
			tags := a.Tags
			if tags == nil {
				tags = []string{}
			}
			args = append(args, a.Pin, tags)
		}
		if _, err := tx.Exec(ctx, q, args...); err != nil {
			return ModerationRow{}, fmt.Errorf("recording: apply %s: %w", a.Kind, err)
		}
	}
	if resolve {
		if _, err := tx.Exec(ctx, `
			UPDATE recording_report SET resolved_at = now(), resolved_by = $2
			 WHERE recording_id = $1 AND resolved_at IS NULL`, id, a.Actor); err != nil {
			return ModerationRow{}, fmt.Errorf("recording: apply: resolve reports: %w", err)
		}
	}
	if err := logAction(ctx, tx, id, a.Actor, a.Kind, a.Note); err != nil {
		return ModerationRow{}, err
	}
	row, err := scanModeration(tx.QueryRow(ctx, moderationSelect+` WHERE r.recording_id = $1`, id))
	if err != nil {
		return ModerationRow{}, fmt.Errorf("recording: apply: read back: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ModerationRow{}, fmt.Errorf("recording: apply: commit: %w", err)
	}
	return row, nil
}

// DeleteByStaff removes a recording and writes the history row, returning its digest so the
// caller can drop the bytes. A recording that is not there is ErrNotFound: unlike a producer's
// delete this one is a decision somebody made about a particular row, and telling them it was
// already gone is the useful answer.
func (r *Repo) DeleteByStaff(ctx context.Context, id, actor, note string) (string, error) {
	if len(note) > MaxReportNote {
		return "", fmt.Errorf("note is longer than %d bytes", MaxReportNote)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("recording: delete: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var sha, origin string
	if err := tx.QueryRow(ctx, `DELETE FROM recording WHERE recording_id = $1 RETURNING sha256, origin`, id).Scan(&sha, &origin); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("recording: delete: %w", err)
	}
	if origin == OriginPlayer {
		// The id is the match id: without this the host could upload it again at once.
		if _, err := tx.Exec(ctx, `
			INSERT INTO recording_tombstone (recording_id, actor) VALUES ($1, $2)
			ON CONFLICT (recording_id) DO UPDATE SET deleted_at = now(), actor = EXCLUDED.actor`, id, actor); err != nil {
			return "", fmt.Errorf("recording: tombstone: %w", err)
		}
	}
	if err := logAction(ctx, tx, id, actor, "delete", note); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("recording: delete: commit: %w", err)
	}
	return sha, nil
}

func logAction(ctx context.Context, tx pgx.Tx, id, actor, action, note string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO recording_moderation_log (recording_id, actor, action, note) VALUES ($1, $2, $3, $4)`,
		id, actor, action, note); err != nil {
		return fmt.Errorf("recording: log %s: %w", action, err)
	}
	return nil
}

// MaxOpenReports bounds the unresolved reports kept for one recording.
const MaxOpenReports = 50

// ReportExemption is how long an unresolved report protects a recording from the retention
// sweep. After it the recording is swept like any other unless staff resolved or pinned it.
const ReportExemption = 90 * 24 * time.Hour

// TombstoneTTL is how long a staff-deleted player recording's id stays refused. It is far
// longer than any upload window.
const TombstoneTTL = 30 * 24 * time.Hour

// Tombstoned reports whether staff deleted a player recording with this id, so the host's
// client cannot create it again.
func (r *Repo) Tombstoned(ctx context.Context, id string) (bool, error) {
	var yes bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recording_tombstone WHERE recording_id = $1)`, id).Scan(&yes)
	if err != nil {
		return false, fmt.Errorf("recording: tombstone check: %w", err)
	}
	return yes, nil
}

// PruneTombstones forgets tombstones older than cutoff.
func (r *Repo) PruneTombstones(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM recording_tombstone WHERE deleted_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("recording: prune tombstones: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ReferencedSHAs returns the subset of shas that some recording names.
func (r *Repo) ReferencedSHAs(ctx context.Context, shas []string) (map[string]bool, error) {
	out := make(map[string]bool, len(shas))
	if len(shas) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT sha256 FROM recording WHERE sha256 = ANY($1::text[])`, shas)
	if err != nil {
		return nil, fmt.Errorf("recording: referenced shas: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("recording: referenced shas: %w", err)
		}
		out[s] = true
	}
	return out, rows.Err()
}
