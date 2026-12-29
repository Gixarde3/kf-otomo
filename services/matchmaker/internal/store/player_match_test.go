package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

func aPlayerOf(t *testing.T, db *store.DB, matchID string) string {
	t.Helper()
	var player string
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT player_id::text FROM match_player WHERE match_id = $1::uuid LIMIT 1`, matchID).Scan(&player); err != nil {
		t.Fatal(err)
	}
	return player
}

// A reconnecting player is answered with the match they were placed in, as formation wrote
// it, for as long as it is active; afterwards it is over, which is not the same answer as a
// player who was never placed.
func TestPlayerMatchIsTheLiveMatchUntilItEnds(t *testing.T) {
	q, _, ctx := newQueue(t)
	matchID, allocationID, _ := formActive(t, q, ctx, 1, 1)
	player := aPlayerOf(t, q.DB, matchID)

	first, err := q.DB.PlayerMatch(ctx, player)
	if err != nil {
		t.Fatalf("PlayerMatch: %v", err)
	}
	again, err := q.DB.PlayerMatch(ctx, player)
	if err != nil {
		t.Fatal(err)
	}
	if first.MatchID != matchID || first.Status != store.MatchActive || string(first.Descriptor) == "" ||
		first.MatchID != again.MatchID || string(first.Descriptor) != string(again.Descriptor) {
		t.Fatalf("PlayerMatch = %+v then %+v, want the same active match %s with its descriptor", first, again, matchID)
	}

	if _, err := q.DB.PlayerMatch(ctx, newID()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a player never placed: err = %v, want ErrNotFound", err)
	}

	if _, err := q.DB.EndPlaced(ctx, matchID, allocationID, "ended"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DB.PlayerMatch(ctx, player); !errors.Is(err, store.ErrMatchEnded) {
		t.Errorf("after the match ended: err = %v, want ErrMatchEnded", err)
	}
}
