package store

import (
	"context"
	"fmt"
)

// QueueDepth counts the parties waiting in each pool: queued, or claimed by a formation that has
// not yet written its match. A claimed party is still waiting as far as its players can tell, and
// counting it keeps the depth from dipping to zero while a slow placement holds a whole lane. It is
// read at scrape time for matchmaker_queue_depth (03-matchmaker §10).
func (d *DB) QueueDepth(ctx context.Context) (map[string]int, error) {
	rows, err := d.Pool.Query(ctx, `
		SELECT pool_id, count(*) FROM queue_entry
		WHERE status IN ('queued', 'claimed')
		GROUP BY pool_id`)
	if err != nil {
		return nil, fmt.Errorf("read the queue depth: %w", err)
	}
	defer rows.Close()
	depth := map[string]int{}
	for rows.Next() {
		var pool string
		var n int
		if err := rows.Scan(&pool, &n); err != nil {
			return nil, fmt.Errorf("read the queue depth: %w", err)
		}
		depth[pool] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the queue depth: %w", err)
	}
	return depth, nil
}
