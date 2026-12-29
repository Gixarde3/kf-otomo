// The audit trail's read (02-ops-gates §13: GET /api/admin/ops/audit).

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// AuditActions are the actions ops writes, the only values an action filter may name.
var AuditActions = []string{AuditAction, UpdateGateAuditAction}

// AuditQuery is one page of the trail, newest first. Before is a keyset cursor: the id of
// the last row of the previous page, or 0 for the first page. Action is "" for every
// action.
type AuditQuery struct {
	Limit  int
	Before int64
	Action string
	// Actor matches the actor's id or name exactly; "" is every actor. From and To bound `at`
	// (inclusive); nil is no bound. They serve the Dashboard's merged audit feed.
	Actor string
	From  *time.Time
	To    *time.Time
}

// AuditRow is one ops_audit row. Before and After are the jsonb images verbatim.
type AuditRow struct {
	ID        int64
	At        time.Time
	ActorID   string
	ActorName string
	Action    string
	Reason    string
	Before    json.RawMessage
	After     json.RawMessage
}

// ReadAudit returns one page of the trail, newest first. Ordering and the cursor are by
// id, which is the insert order: two edits in the same instant still have an order, and a
// row written while a reader pages cannot appear twice or be skipped behind the cursor.
func (d *DB) ReadAudit(ctx context.Context, q AuditQuery) ([]AuditRow, error) {
	rows, err := d.Pool.Query(ctx,
		`SELECT id, at, actor_id, actor_name, action, reason, before, after
		   FROM ops_audit
		  WHERE ($1 = 0 OR id < $1) AND ($2 = '' OR action = $2)
		    AND ($4 = '' OR actor_id = $4 OR actor_name = $4)
		    AND ($5::timestamptz IS NULL OR at >= $5) AND ($6::timestamptz IS NULL OR at <= $6)
		  ORDER BY id DESC
		  LIMIT $3`,
		q.Before, q.Action, q.Limit, q.Actor, q.From, q.To)
	if err != nil {
		return nil, fmt.Errorf("read audit: %w", err)
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var a AuditRow
		var before, after []byte
		if err := rows.Scan(&a.ID, &a.At, &a.ActorID, &a.ActorName, &a.Action, &a.Reason, &before, &after); err != nil {
			return nil, fmt.Errorf("read audit: %w", err)
		}
		a.At = a.At.UTC()
		a.Before, a.After = before, after
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read audit: %w", err)
	}
	return out, nil
}
