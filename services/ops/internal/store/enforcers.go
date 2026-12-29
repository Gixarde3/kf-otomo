package store

import (
	"context"
	"fmt"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
)

// WriteEnforcers upserts what this copy saw of each enforcer into ops_enforcer_seen, the
// record every copy's status route reads (enforcers.Tracker.Seen). A row moves only to a
// later poll: a copy that flushes late cannot replace the newer poll another copy wrote.
func (d *DB) WriteEnforcers(ctx context.Context, entries []enforcers.Entry) error {
	if len(entries) == 0 {
		return nil
	}
	roles := make([]string, len(entries))
	instances := make([]string, len(entries))
	revisions := make([]int64, len(entries))
	seen := make([]time.Time, len(entries))
	for i, e := range entries {
		roles[i], instances[i], revisions[i], seen[i] = string(e.Role), e.Instance, e.HeldRevision, e.LastSeen.UTC()
	}
	_, err := d.Pool.Exec(ctx, `
		INSERT INTO ops_enforcer_seen (role, instance, held_revision, last_seen)
		SELECT * FROM unnest($1::text[], $2::text[], $3::bigint[], $4::timestamptz[])
		ON CONFLICT (role, instance) DO UPDATE
		SET held_revision = excluded.held_revision, last_seen = excluded.last_seen
		WHERE ops_enforcer_seen.last_seen <= excluded.last_seen`,
		roles, instances, revisions, seen)
	if err != nil {
		return fmt.Errorf("write the enforcer record: %w", err)
	}
	return nil
}

// ReadEnforcers returns at most limit rows last seen at or after since, newest first.
func (d *DB) ReadEnforcers(ctx context.Context, since time.Time, limit int) ([]enforcers.Entry, error) {
	rows, err := d.Pool.Query(ctx, `
		SELECT role, instance, held_revision, last_seen FROM ops_enforcer_seen
		WHERE last_seen >= $1 ORDER BY last_seen DESC LIMIT $2`, since.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("read the enforcer record: %w", err)
	}
	defer rows.Close()
	var out []enforcers.Entry
	for rows.Next() {
		var e enforcers.Entry
		var role string
		if err := rows.Scan(&role, &e.Instance, &e.HeldRevision, &e.LastSeen); err != nil {
			return nil, fmt.Errorf("read the enforcer record: %w", err)
		}
		e.Role = servicekey.Role(role)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the enforcer record: %w", err)
	}
	return out, nil
}

// PruneEnforcers deletes rows last seen before before: enforcers that stopped polling
// longer ago than the console lists them (enforcers.Retention).
func (d *DB) PruneEnforcers(ctx context.Context, before time.Time) error {
	if _, err := d.Pool.Exec(ctx, `DELETE FROM ops_enforcer_seen WHERE last_seen < $1`, before.UTC()); err != nil {
		return fmt.Errorf("prune the enforcer record: %w", err)
	}
	return nil
}
