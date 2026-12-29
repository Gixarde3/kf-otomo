package store

import (
	"context"
	"fmt"
	"time"

	"uuid"
)

// FactWindow is one player's measurement window for Session's experiment metrics
// (design/37 §11.2): [From, To).
type FactWindow struct {
	PlayerID uuid.UUID
	From, To time.Time
}

// ExperimentFact is what the economy recorded for one player in one window.
type ExperimentFact struct {
	// Spent is the money the player paid into a sink (every paid operation: spend, purchase,
	// roll, consume, early claim), summed over currencies.
	Spent int64 `json:"spent"`
	// Matches is the matches the platform recorded the player in that ended inside the window.
	Matches int64 `json:"matches"`
}

// ExperimentFacts answers each window, in order. Money paid is the player's debits whose
// transaction credits a sink account, which is exactly what spend() writes; a transfer to
// escrow or another player is not spending. A match is a match_claim row, the platform's own
// record that the player was in a match that ended.
func (d *DB) ExperimentFacts(ctx context.Context, windows []FactWindow) ([]ExperimentFact, error) {
	out := make([]ExperimentFact, len(windows))
	if len(windows) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, len(windows))
	froms := make([]time.Time, len(windows))
	tos := make([]time.Time, len(windows))
	for i, w := range windows {
		ids[i], froms[i], tos[i] = w.PlayerID, w.From, w.To
	}
	rows, err := d.Pool.Query(ctx, `
		WITH w AS (
			SELECT * FROM unnest($1::uuid[], $2::timestamptz[], $3::timestamptz[]) WITH ORDINALITY AS w(player_id, t_from, t_to, ord)
		)
		SELECT w.ord,
		       COALESCE((
		         SELECT sum(-e.delta)
		           FROM ledger_account a
		           JOIN ledger_entry e ON e.account_id = a.id
		          WHERE a.owner_kind = 'player' AND a.owner_id = w.player_id
		            AND e.created_at >= w.t_from AND e.created_at < w.t_to AND e.delta < 0
		            AND EXISTS (
		              SELECT 1 FROM ledger_entry s JOIN ledger_account sa ON sa.id = s.account_id
		               WHERE s.txn_id = e.txn_id AND sa.owner_kind = 'system:sink' AND s.delta > 0)
		       ), 0)::bigint,
		       (SELECT count(*) FROM match_claim c
		         WHERE c.player_id = w.player_id AND c.ended_at >= w.t_from AND c.ended_at < w.t_to)
		  FROM w`, ids, froms, tos)
	if err != nil {
		return nil, fmt.Errorf("experiment facts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ord int64
		var f ExperimentFact
		if err := rows.Scan(&ord, &f.Spent, &f.Matches); err != nil {
			return nil, fmt.Errorf("experiment facts: %w", err)
		}
		out[ord-1] = f
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("experiment facts: %w", err)
	}
	return out, nil
}
