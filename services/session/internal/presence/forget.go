package presence

import (
	"context"
	"fmt"
)

// Forget removes a player's lease and their place in the online set (design/41 §5). It
// reports how many entries were removed; a second call removes none.
func (s *Store) Forget(ctx context.Context, player string) (int64, error) {
	cmds := s.vk.DoMulti(ctx,
		s.vk.B().Zrem().Key(onlineKey).Member(player).Build(),
		s.vk.B().Del().Key(leaseKey(player)).Build(),
	)
	var total int64
	for _, r := range cmds {
		n, err := r.AsInt64()
		if err != nil {
			return total, fmt.Errorf("presence: forget %s: %w", player, err)
		}
		total += n
	}
	return total, nil
}
