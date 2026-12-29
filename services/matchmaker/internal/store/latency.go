package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/valkey-io/valkey-go"
)

// LatencyTTL is how long a player's reported latencies are kept (design/43 §2): long
// enough to cover a lobby, short enough that a player who moved is measured again.
const LatencyTTL = 10 * time.Minute

// Latencies keeps each player's last reported round trip to each region, in Valkey under
// {prefix}latency:{player_id}. It is a hint for placement and never the truth of anything:
// a lost or expired figure only makes a party play in the default region.
type Latencies struct {
	vk     valkey.Client
	prefix string
}

// NewLatencies stores under prefix (DefaultIndexPrefix in deployment).
func NewLatencies(vk valkey.Client, prefix string) *Latencies {
	return &Latencies{vk: vk, prefix: prefix}
}

func (l *Latencies) key(playerID string) string { return l.prefix + "latency:" + playerID }

// Put replaces playerID's figures. An empty map deletes them.
func (l *Latencies) Put(ctx context.Context, playerID string, ms map[string]int) error {
	if len(ms) == 0 {
		return l.vk.Do(ctx, l.vk.B().Del().Key(l.key(playerID)).Build()).Error()
	}
	raw, err := json.Marshal(ms)
	if err != nil {
		return err
	}
	return l.vk.Do(ctx, l.vk.B().Set().Key(l.key(playerID)).Value(string(raw)).Ex(LatencyTTL).Build()).Error()
}

// Get reads the figures of each player, in order; a player with none (or an unreadable
// entry) is a nil map.
func (l *Latencies) Get(ctx context.Context, playerIDs []string) ([]map[string]int, error) {
	out := make([]map[string]int, len(playerIDs))
	if len(playerIDs) == 0 {
		return out, nil
	}
	keys := make([]string, len(playerIDs))
	for i, id := range playerIDs {
		keys[i] = l.key(id)
	}
	vals, err := l.vk.Do(ctx, l.vk.B().Mget().Key(keys...).Build()).ToArray()
	if err != nil {
		return nil, fmt.Errorf("read latencies: %w", err)
	}
	for i, v := range vals {
		s, err := v.ToString()
		if err != nil {
			continue // nil: no figures
		}
		var m map[string]int
		if json.Unmarshal([]byte(s), &m) == nil {
			out[i] = m
		}
	}
	return out, nil
}
