// The snapshot read (02-ops-gates R58).

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// updateCacheSelect is the cache row, in the order ChannelRow scans it.
const updateCacheSelect = `SELECT channel, release_id, manifest_etag, min_client_version, client_update, synced_at, revision
	 FROM ops_update_cache ORDER BY channel`

// ReadSnapshot reads the maintenance row, the update gate document and every
// update-cache row in one repeatable-read, read-only transaction and assembles the body
// from them. Every read sees one moment, so the revision and the bytes always describe
// the same policy.
func (d *DB) ReadSnapshot(ctx context.Context) (snapshot.Snapshot, error) {
	tx, err := d.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return snapshot.Snapshot{}, fmt.Errorf("read snapshot: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var m snapshot.MaintenanceRow
	err = tx.QueryRow(ctx,
		`SELECT revision, mode, block_login, starts_at, ends_at, warn_lead_seconds,
		        exempt_classes, notice_id, title, message, updated_by, updated_at
		 FROM ops_maintenance WHERE id = 1`).Scan(
		&m.Revision, &m.Mode, &m.BlockLogin, &m.StartsAt, &m.EndsAt, &m.WarnLeadSeconds,
		&m.ExemptClasses, &m.NoticeID, &m.Title, &m.Message, &m.UpdatedBy, &m.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return snapshot.Snapshot{}, fmt.Errorf("read snapshot: the maintenance row is missing (run ops migrate): %w", ErrNotFound)
	}
	if err != nil {
		return snapshot.Snapshot{}, fmt.Errorf("read snapshot: maintenance: %w", err)
	}

	var gates snapshot.UpdateGateRow
	err = tx.QueryRow(ctx,
		`SELECT `+updateGateColumns+` FROM ops_update_gate WHERE id = 1`).Scan(
		&gates.Revision, &gates.Gates, &gates.UpdatedBy, &gates.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return snapshot.Snapshot{}, fmt.Errorf("read snapshot: the update gate document is missing (run ops migrate): %w", ErrNotFound)
	}
	if err != nil {
		return snapshot.Snapshot{}, fmt.Errorf("read snapshot: update gate: %w", err)
	}

	rows, err := tx.Query(ctx, updateCacheSelect)
	if err != nil {
		return snapshot.Snapshot{}, fmt.Errorf("read snapshot: update cache: %w", err)
	}
	channels, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (snapshot.ChannelRow, error) {
		var c snapshot.ChannelRow
		err := row.Scan(&c.Channel, &c.ReleaseID, &c.ManifestETag, &c.MinClientVersion, &c.ClientUpdate, &c.SyncedAt, &c.Revision)
		return c, err
	})
	if err != nil {
		return snapshot.Snapshot{}, fmt.Errorf("read snapshot: update cache: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return snapshot.Snapshot{}, fmt.Errorf("read snapshot: commit: %w", err)
	}
	return snapshot.Assemble(m, channels, gates)
}

// ReadUpdateCache reads the reconciler's per-channel cache on its own, for the admin
// API's sync-status panel (OG-9: "read-only view of the live release's client_update",
// with the release id and when it was copied). It is a diagnostic, so it takes the
// pool rather than a transaction: nothing downstream compares it with the gate
// document it is shown beside, and each row states its own synced_at.
func (d *DB) ReadUpdateCache(ctx context.Context) ([]snapshot.ChannelRow, error) {
	rows, err := d.Pool.Query(ctx, updateCacheSelect)
	if err != nil {
		return nil, fmt.Errorf("read update cache: %w", err)
	}
	channels, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (snapshot.ChannelRow, error) {
		var c snapshot.ChannelRow
		err := row.Scan(&c.Channel, &c.ReleaseID, &c.ManifestETag, &c.MinClientVersion, &c.ClientUpdate, &c.SyncedAt, &c.Revision)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("read update cache: %w", err)
	}
	return channels, nil
}
