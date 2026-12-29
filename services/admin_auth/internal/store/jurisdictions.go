package store

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
)

// Staff roles in other jurisdictions (design/48-console-federation-and-multi-host.md §5): what a staff
// member may see of a federated control plane through this console. Kept apart from staff_user.roles,
// which is this jurisdiction's own ladder and is not widened by any row here.

// JurisdictionRoles returns staffID's role per other jurisdiction; an empty map when it has none.
func (d *DB) JurisdictionRoles(ctx context.Context, staffID string) (map[string]string, error) {
	rows, err := d.Pool.Query(ctx, `SELECT jurisdiction, role FROM staff_jurisdiction_role WHERE staff_id = $1::uuid`, staffID)
	if err != nil {
		return nil, fmt.Errorf("jurisdiction roles: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var j, r string
		if err := rows.Scan(&j, &r); err != nil {
			return nil, fmt.Errorf("jurisdiction roles: %w", err)
		}
		out[j] = r
	}
	return out, rows.Err()
}

// SetJurisdictionRoles replaces staffID's roles in other jurisdictions with roles, under the same rules
// as UpdateUser (no change to the root account through the API, none to one's own account), and
// writes a user.jurisdictions audit row with the before and after.
func (d *DB) SetJurisdictionRoles(ctx context.Context, staffID, actorID string, roles map[string]string, actor Entry) (map[string]string, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("set jurisdiction roles: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var isRoot bool
	err = tx.QueryRow(ctx, `SELECT is_root FROM staff_user WHERE id = $1::uuid FOR UPDATE`, staffID).Scan(&isRoot)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("set jurisdiction roles: %w", ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("set jurisdiction roles: lookup: %w", err)
	}
	if isRoot {
		return nil, ErrRootProtected
	}
	if staffID == actorID {
		return nil, ErrSelfModification
	}
	before := map[string]string{}
	rows, err := tx.Query(ctx, `SELECT jurisdiction, role FROM staff_jurisdiction_role WHERE staff_id = $1::uuid`, staffID)
	if err != nil {
		return nil, fmt.Errorf("set jurisdiction roles: read: %w", err)
	}
	for rows.Next() {
		var j, r string
		if err := rows.Scan(&j, &r); err != nil {
			rows.Close()
			return nil, err
		}
		before[j] = r
	}
	rows.Close()
	if _, err := tx.Exec(ctx, `DELETE FROM staff_jurisdiction_role WHERE staff_id = $1::uuid`, staffID); err != nil {
		return nil, fmt.Errorf("set jurisdiction roles: clear: %w", err)
	}
	keys := make([]string, 0, len(roles))
	for j := range roles {
		keys = append(keys, j)
	}
	sort.Strings(keys)
	for _, j := range keys {
		if _, err := tx.Exec(ctx, `INSERT INTO staff_jurisdiction_role (staff_id, jurisdiction, role, granted_by) VALUES ($1::uuid, $2, $3, $4::uuid)`,
			staffID, j, roles[j], actorID); err != nil {
			return nil, fmt.Errorf("set jurisdiction roles: insert %s: %w", j, err)
		}
	}
	if err := insertAuditDetails(ctx, tx, actor, "user.jurisdictions", staffID, map[string]any{"before": before, "after": roles}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("set jurisdiction roles: commit: %w", err)
	}
	return roles, nil
}
