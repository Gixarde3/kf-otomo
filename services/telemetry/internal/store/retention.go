package store

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"
)

// partitionLockKey is the advisory lock partition creation takes ("tel" + "p").
const partitionLockKey = 0x74656c70

var partitionName = regexp.MustCompile(`^client_session_y([0-9]{4})m([0-9]{2})$`)

func partitionFor(t time.Time) (name string, from, to time.Time) {
	t = t.UTC()
	from = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	to = from.AddDate(0, 1, 0)
	return fmt.Sprintf("client_session_y%04dm%02d", from.Year(), int(from.Month())), from, to
}

// EnsurePartitions creates the session partitions for the month of now and the two after it. The
// identifier and the bounds come from the clock, not from a client; the identifier is quoted anyway.
func (d *DB) EnsurePartitions(ctx context.Context, now time.Time) error {
	// CREATE TABLE IF NOT EXISTS is not safe against a concurrent CREATE of the same table (the second
	// loses with "already exists"), and two callers can meet: the sweep and an ingest that found no
	// partition, or two replicas. A transaction-scoped advisory lock makes them take turns.
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, partitionLockKey); err != nil {
		return fmt.Errorf("lock partitions: %w", err)
	}
	for i := 0; i < 3; i++ {
		name, from, to := partitionFor(now.AddDate(0, i, 0))
		sql := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF client_session FOR VALUES FROM ('%s') TO ('%s')`,
			pgx.Identifier{name}.Sanitize(), from.Format("2006-01-02 15:04:05+00"), to.Format("2006-01-02 15:04:05+00"))
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("create partition %s: %w", name, err)
		}
	}
	return tx.Commit(ctx)
}

// DropExpiredPartitions drops every session partition whose whole month ended before cutoff, and
// returns their names. A partition that straddles the cutoff is kept; DeleteSessionsBefore trims it.
//
// Several copies of the service may run the sweep (design/38-replica-audit.md). The sweep's lease
// already keeps two current copies apart; the partition lock and DROP TABLE IF EXISTS also cover a
// copy of the previous release during a rolling deploy, which drops without either, so the second
// caller finds the partition gone instead of failing on it.
func (d *DB) DropExpiredPartitions(ctx context.Context, cutoff time.Time) ([]string, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, partitionLockKey); err != nil {
		return nil, fmt.Errorf("lock partitions: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT c.relname FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_class p ON p.oid = i.inhparent
		WHERE p.relname = 'client_session' AND p.relnamespace = 'public'::regnamespace`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var dropped []string
	for _, n := range names {
		m := partitionName.FindStringSubmatch(n)
		if m == nil {
			continue // a partition this service did not name is not this service's to drop
		}
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		end := time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
		if end.After(cutoff) {
			continue
		}
		if _, err := tx.Exec(ctx, `DROP TABLE IF EXISTS `+pgx.Identifier{n}.Sanitize()); err != nil {
			return nil, fmt.Errorf("drop partition %s: %w", n, err)
		}
		dropped = append(dropped, n)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("drop partitions: %w", err)
	}
	return dropped, nil
}

// DeleteSessionsBefore removes rows older than cutoff from the partitions that remain.
func (d *DB) DeleteSessionsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	ct, err := d.Pool.Exec(ctx, `DELETE FROM client_session WHERE started_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return ct.RowsAffected(), nil
}

// DeleteRollupsBefore removes rollup rows older than cutoff from every daily table and returns how many.
func (d *DB) DeleteRollupsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for _, q := range []string{
		`DELETE FROM session_daily WHERE day < ($1::timestamptz AT TIME ZONE 'UTC')::date`,
		`DELETE FROM analytics_event_daily WHERE day < ($1::timestamptz AT TIME ZONE 'UTC')::date`,
		`DELETE FROM analytics_event_prop_daily WHERE day < ($1::timestamptz AT TIME ZONE 'UTC')::date`,
		`DELETE FROM analytics_event_metric_daily WHERE day < ($1::timestamptz AT TIME ZONE 'UTC')::date`,
		`DELETE FROM crash_group_daily WHERE day < ($1::timestamptz AT TIME ZONE 'UTC')::date`,
	} {
		ct, err := d.Pool.Exec(ctx, q, cutoff)
		if err != nil {
			return total, err
		}
		total += ct.RowsAffected()
	}
	return total, nil
}

// DeleteDevicesBefore removes hardware profiles not seen since cutoff.
func (d *DB) DeleteDevicesBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	ct, err := d.Pool.Exec(ctx, `DELETE FROM device_profile WHERE last_seen < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return ct.RowsAffected(), nil
}

// DeleteCrashEventsBefore removes events older than cutoff and returns those that had a log file.
func (d *DB) DeleteCrashEventsBefore(ctx context.Context, cutoff time.Time) (deleted int64, withLog []uuid.UUID, err error) {
	return d.deleteEvents(ctx, `DELETE FROM crash_event WHERE received_at < $1 RETURNING id::text, log_stored`, cutoff)
}

// DeleteStaleGroups removes groups last seen before cutoff, with their events, and returns the events
// that had a log file.
func (d *DB) DeleteStaleGroups(ctx context.Context, cutoff time.Time) (groups int64, withLog []uuid.UUID, err error) {
	_, withLog, err = d.deleteEvents(ctx,
		`DELETE FROM crash_event WHERE group_id IN (SELECT id FROM crash_group WHERE last_seen < $1) RETURNING id::text, log_stored`, cutoff)
	if err != nil {
		return 0, nil, err
	}
	ct, err := d.Pool.Exec(ctx, `DELETE FROM crash_group WHERE last_seen < $1`, cutoff)
	if err != nil {
		return 0, withLog, err
	}
	return ct.RowsAffected(), withLog, nil
}

func (d *DB) deleteEvents(ctx context.Context, sql string, arg any) (int64, []uuid.UUID, error) {
	rows, err := d.Pool.Query(ctx, sql, arg)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var n int64
	var with []uuid.UUID
	for rows.Next() {
		var id string
		var had bool
		if err := rows.Scan(&id, &had); err != nil {
			return n, with, err
		}
		n++
		if u, perr := uuid.Parse(id); perr == nil && had {
			with = append(with, u)
		}
	}
	return n, with, rows.Err()
}

// LogEvents returns the ids of every event that claims a stored log, for the orphan sweep.
func (d *DB) LogEvents(ctx context.Context) (map[uuid.UUID]bool, error) {
	rows, err := d.Pool.Query(ctx, `SELECT id::text FROM crash_event WHERE log_stored`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if u, perr := uuid.Parse(id); perr == nil {
			out[u] = true
		}
	}
	return out, rows.Err()
}

// OldestLogEvents returns up to limit events whose log is on volume, oldest first, for cap eviction.
//
// Only that volume's: a copy evicts to free its own disk, and a log on another volume is neither its
// to delete nor freed by deleting it (design/38-replica-audit.md, risk 4). Rows written by a release
// that did not record the volume (log_volume NULL) are left out until a sweep that sees their file
// adopts them (AdoptLogs).
func (d *DB) OldestLogEvents(ctx context.Context, volume string, limit int) ([]uuid.UUID, error) {
	rows, err := d.Pool.Query(ctx, `SELECT id::text FROM crash_event WHERE log_stored AND log_volume = $1
		ORDER BY received_at ASC, id LIMIT $2`, volume, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if u, perr := uuid.Parse(id); perr == nil {
			out = append(out, u)
		}
	}
	return out, rows.Err()
}

// AdoptLogs records volume as the home of those of ids whose row has no volume yet: rows written by a
// release that did not record one. The sweep passes the logs it found on its own volume, so a row is
// adopted only by a volume that holds its file. Copies sharing that volume adopt the same rows with the
// same id, which is harmless.
func (d *DB) AdoptLogs(ctx context.Context, volume string, ids []uuid.UUID) (int64, error) {
	if len(ids) == 0 || volume == "" {
		return 0, nil
	}
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = id.String()
	}
	ct, err := d.Pool.Exec(ctx, `UPDATE crash_event SET log_volume = $1
		WHERE id = ANY($2::uuid[]) AND log_stored AND log_volume IS NULL`, volume, s)
	if err != nil {
		return 0, err
	}
	return ct.RowsAffected(), nil
}

// MarkLogsRemoved records that the logs of these events are gone. Callers pass only logs they have
// seen to be absent from the volume the row names.
func (d *DB) MarkLogsRemoved(ctx context.Context, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = id.String()
	}
	_, err := d.Pool.Exec(ctx, `UPDATE crash_event SET log_stored = false WHERE id = ANY($1::uuid[])`, s)
	return err
}

// Gauges is what the sweep publishes.
type Gauges struct {
	OpenGroups     int64
	RegressedOpen  int64
	Sessions30d    int64
	SessionRows    int64
	CrashEventRows int64
}

// Gauges reads the counts the metrics report.
func (d *DB) Gauges(ctx context.Context) (Gauges, error) {
	var g Gauges
	err := d.Pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM crash_group WHERE status = 'open'),
			(SELECT count(*) FROM crash_group WHERE status = 'open' AND regressed),
			(SELECT coalesce(sum(sessions), 0) FROM session_daily WHERE day >= (now() AT TIME ZONE 'UTC')::date - 29),
			(SELECT coalesce(sum(n_live_tup), 0) FROM pg_stat_user_tables WHERE relname LIKE 'client_session\_y%'),
			(SELECT count(*) FROM crash_event)`).
		Scan(&g.OpenGroups, &g.RegressedOpen, &g.Sessions30d, &g.SessionRows, &g.CrashEventRows)
	return g, err
}
