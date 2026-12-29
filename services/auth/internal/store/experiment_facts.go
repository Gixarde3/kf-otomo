package store

import (
	"context"
	"fmt"
	"time"
)

// LoginWindow is one player's measurement window for the experiment metrics (design/37 §11.2):
// [From, To).
type LoginWindow struct {
	AccountID string
	From, To  time.Time
}

// CountSignIns counts each window's successful sign-ins, in order: auth_login_event rows with
// outcome ok whose method is a sign-in (not a link, an unlink or an erasure). The rows are
// reaped after 90 days, which is far longer than any metric window.
func (d *DB) CountSignIns(ctx context.Context, windows []LoginWindow) ([]int64, error) {
	out := make([]int64, len(windows))
	if len(windows) == 0 {
		return out, nil
	}
	ids := make([]string, len(windows))
	froms := make([]time.Time, len(windows))
	tos := make([]time.Time, len(windows))
	for i, w := range windows {
		ids[i], froms[i], tos[i] = w.AccountID, w.From, w.To
	}
	rows, err := d.Pool.Query(ctx, `
		SELECT w.ord, count(e.event_id)
		  FROM unnest($1::uuid[], $2::timestamptz[], $3::timestamptz[]) WITH ORDINALITY AS w(account_id, t_from, t_to, ord)
		  LEFT JOIN auth_login_event e
		    ON e.account_id = w.account_id AND e.created_at >= w.t_from AND e.created_at < w.t_to
		   AND e.outcome = 'ok' AND e.method <> $4 AND strpos(e.method, ':') = 0
		 GROUP BY w.ord`, ids, froms, tos, MethodErase)
	if err != nil {
		return nil, fmt.Errorf("count sign-ins: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ord, n int64
		if err := rows.Scan(&ord, &n); err != nil {
			return nil, fmt.Errorf("count sign-ins: %w", err)
		}
		out[ord-1] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count sign-ins: %w", err)
	}
	return out, nil
}
