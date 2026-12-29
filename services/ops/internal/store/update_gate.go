// The operator-authored update gate's read and write (02-ops-gates OG-9, R25, R6).

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// updateGateColumns is the whole row, in the order UpdateGateRow scans it.
const updateGateColumns = `revision, gates, updated_by, updated_at`

// UpdateGateWrite is one operator edit of the update gate: the whole list, the person
// to credit for it, and the note the audit trail keeps.
//
// The whole list rather than one gate, because the record is one document with a
// revision. Replacing it in one statement is what makes the audit's before image a
// complete statement of the change - including the gates this save removed, which a
// per-row API would have to reconstruct from two sources to say.
type UpdateGateWrite struct {
	// Gates is the canonical jsonb array, from snapshot.EncodeGates.
	Gates     []byte
	ActorID   string
	ActorName string
	Reason    string
}

// ReadUpdateGate reads the one update gate document. A missing row is ErrNotFound,
// which the caller turns into "unavailable": it means the schema was never migrated,
// not that no gate is set.
func (d *DB) ReadUpdateGate(ctx context.Context) (snapshot.UpdateGateRow, error) {
	var row snapshot.UpdateGateRow
	err := d.Pool.QueryRow(ctx,
		`SELECT `+updateGateColumns+` FROM ops_update_gate WHERE id = 1`).Scan(
		&row.Revision, &row.Gates, &row.UpdatedBy, &row.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return snapshot.UpdateGateRow{},
			fmt.Errorf("read update gate: the document is missing (run ops migrate): %w", ErrNotFound)
	}
	if err != nil {
		return snapshot.UpdateGateRow{}, fmt.Errorf("read update gate: %w", err)
	}
	return row, nil
}

// WriteUpdateGate replaces the document and records who changed it, in one transaction.
//
// The row is read FOR UPDATE and the new revision comes from nextRevision, so two
// operators saving at once are serialised into two revisions rather than one lost update,
// above every revision stored or held by an enforcer (R6). The audit row holds the document before and after (R25); the before
// image is the row as this transaction found it, not as the browser last saw it, so the
// trail is correct even when the writer was working from a stale screen.
func (d *DB) WriteUpdateGate(ctx context.Context, w UpdateGateWrite) (snapshot.UpdateGateRow, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return snapshot.UpdateGateRow{}, fmt.Errorf("write update gate: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var before snapshot.UpdateGateRow
	err = tx.QueryRow(ctx,
		`SELECT `+updateGateColumns+` FROM ops_update_gate WHERE id = 1 FOR UPDATE`).Scan(
		&before.Revision, &before.Gates, &before.UpdatedBy, &before.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return snapshot.UpdateGateRow{},
			fmt.Errorf("write update gate: the document is missing (run ops migrate): %w", ErrNotFound)
	}
	if err != nil {
		return snapshot.UpdateGateRow{}, fmt.Errorf("write update gate: read for update: %w", err)
	}

	revision, err := nextRevision(ctx, tx)
	if err != nil {
		return snapshot.UpdateGateRow{}, fmt.Errorf("write update gate: %w", err)
	}
	var after snapshot.UpdateGateRow
	err = tx.QueryRow(ctx,
		`UPDATE ops_update_gate
		    SET gates = $1::jsonb, revision = $3,
		        updated_by = $2, updated_at = now()
		  WHERE id = 1
		 RETURNING `+updateGateColumns,
		string(w.Gates), w.ActorID, revision).Scan(
		&after.Revision, &after.Gates, &after.UpdatedBy, &after.UpdatedAt)
	if err != nil {
		return snapshot.UpdateGateRow{}, fmt.Errorf("write update gate: update: %w", err)
	}

	if err := insertUpdateGateAudit(ctx, tx, before, after, w); err != nil {
		return snapshot.UpdateGateRow{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return snapshot.UpdateGateRow{}, fmt.Errorf("write update gate: commit: %w", err)
	}
	return after, nil
}

// UpdateGateAuditAction is the action every update gate edit records in ops_audit. One
// value, so a reader of the trail does not have to guess which spellings mean the same
// act - and distinct from maintenance.update, because the two are separate control
// planes with separate revisions (design/25-ops-gates §1).
const UpdateGateAuditAction = "update_gate.update"

// updateGateAuditBody is the jsonb shape ops_audit keeps for this document: the policy,
// without the audit's own bookkeeping about who wrote it.
type updateGateAuditBody struct {
	Revision  int64           `json:"revision"`
	Gates     json.RawMessage `json:"gates"`
	UpdatedBy string          `json:"updated_by"`
	UpdatedAt string          `json:"updated_at"`
}

// insertUpdateGateAudit writes the before and after images.
func insertUpdateGateAudit(ctx context.Context, tx pgx.Tx, before, after snapshot.UpdateGateRow, w UpdateGateWrite) error {
	beforeBody, err := marshalUpdateGateAuditBody(before)
	if err != nil {
		return fmt.Errorf("write update gate: audit before: %w", err)
	}
	afterBody, err := marshalUpdateGateAuditBody(after)
	if err != nil {
		return fmt.Errorf("write update gate: audit after: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO ops_audit (actor_id, actor_name, action, reason, before, after)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6::jsonb)`,
		w.ActorID, w.ActorName, UpdateGateAuditAction, w.Reason,
		string(beforeBody), string(afterBody)); err != nil {
		return fmt.Errorf("write update gate: audit: %w", err)
	}
	return nil
}

// marshalUpdateGateAuditBody renders one image. The gates stay the column's own bytes:
// re-encoding them here would let the audit's copy of a policy differ from the stored
// one in key order, and the trail is compared by eye.
func marshalUpdateGateAuditBody(row snapshot.UpdateGateRow) ([]byte, error) {
	gates := json.RawMessage(row.Gates)
	if len(gates) == 0 {
		gates = json.RawMessage(`[]`)
	}
	return json.Marshal(updateGateAuditBody{
		Revision:  row.Revision,
		Gates:     gates,
		UpdatedBy: row.UpdatedBy,
		UpdatedAt: row.UpdatedAt.UTC().Format(time.RFC3339),
	})
}

// WriteUpdateCache stores one channel's policy from Patch and gives it the next revision
// (nextRevision, R6). Only the reconciler calls it (R57). A row that already says this is
// left alone, so a repeated write cannot move the revision: the condition is here as well
// as in the reconciler because two replicas can both hear of a release. The row is locked
// before the revision is taken, so a write that changes nothing takes none.
func (d *DB) WriteUpdateCache(ctx context.Context, row snapshot.ChannelRow, source string) error {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("write update cache %s: begin: %w", row.Channel, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var releaseID int64
	var etag string
	err = tx.QueryRow(ctx,
		`SELECT release_id, manifest_etag FROM ops_update_cache WHERE channel = $1 FOR UPDATE`,
		row.Channel).Scan(&releaseID, &etag)
	switch {
	case err == nil && releaseID == row.ReleaseID && etag == row.ManifestETag:
		return nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("write update cache %s: read for update: %w", row.Channel, err)
	}
	revision, err := nextRevision(ctx, tx)
	if err != nil {
		return fmt.Errorf("write update cache %s: %w", row.Channel, err)
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO ops_update_cache
		     (channel, release_id, manifest_etag, min_client_version, client_update, synced_at, source, revision)
		 VALUES ($1, $2, $3, $4, $5, now(), $6, $7)
		 ON CONFLICT (channel) DO UPDATE SET
		     release_id = EXCLUDED.release_id, manifest_etag = EXCLUDED.manifest_etag,
		     min_client_version = EXCLUDED.min_client_version, client_update = EXCLUDED.client_update,
		     synced_at = EXCLUDED.synced_at, source = EXCLUDED.source, revision = EXCLUDED.revision
		 WHERE (ops_update_cache.release_id, ops_update_cache.manifest_etag)
		       IS DISTINCT FROM (EXCLUDED.release_id, EXCLUDED.manifest_etag)`,
		row.Channel, row.ReleaseID, row.ManifestETag, row.MinClientVersion, row.ClientUpdate, source, revision)
	if err != nil {
		return fmt.Errorf("write update cache %s: %w", row.Channel, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("write update cache %s: commit: %w", row.Channel, err)
	}
	return nil
}
