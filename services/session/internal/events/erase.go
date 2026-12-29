package events

import (
	"context"
	"errors"
	"fmt"
)

// ErasePlayer deletes a player's event stream and its counter (design/41 §5): the events are
// notifications about the player's own state, and an erased player has none. A client still
// polling with an old cursor is told to resync and finds an empty stream. It reports how many
// keys were removed; a second call removes none.
func (c *Client) ErasePlayer(ctx context.Context, playerID string) (int64, error) {
	if playerID == "" {
		return 0, errors.New("events: erase without a player id")
	}
	n, err := c.vk.Do(ctx, c.vk.B().Del().Key(eventsKey(playerID), seqKey(playerID)).Build()).AsInt64()
	if err != nil {
		return 0, fmt.Errorf("events: erase stream of %s: %w", playerID, err)
	}
	return n, nil
}
