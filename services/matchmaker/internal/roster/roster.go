// Package roster builds the signed roster of a peer-hosted match (docs/p2p-wire-contract.md
// §3.4, design 31 §5): who is in it, what each player is called and which items they hold.
//
// A p2p_host host simulates the match but holds no Session or Economy key, so it cannot ask who
// may play or which items a player owns; the peers need the same answer to agree with it. This
// service owns the match's roster, so it gathers the rest once (Session for names, Economy for
// held items under one id prefix) and has the Allocator sign it with the placement-claim key
// every client already trusts for tickets.
package roster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
)

// Players is the match's formed roster. *store.Matches implements it.
type Players interface {
	Players(ctx context.Context, matchID string) ([]string, error)
}

// Names reads a player's display name. *session.Client implements it.
type Names interface {
	DisplayName(ctx context.Context, playerID string) (string, error)
}

// Owned reads held items by id prefix. *economy.Client implements it.
type Owned interface {
	OwnedItems(ctx context.Context, playerIDs []string, prefix string) (map[string][]string, error)
}

// Signer has the Allocator sign a roster. *allocation.Client implements it.
type Signer interface {
	SignRoster(ctx context.Context, matchID string, members []allocation.RosterMember) (json.RawMessage, error)
}

// CacheFor is how long a signed roster is reused for the same match. Every player of a match
// asks for it within seconds of each other; a roster stays valid for hours (the Allocator's
// RosterTTL), so a short reuse costs nothing and saves N reads of Session and Economy.
const CacheFor = 2 * time.Minute

// ErrEmpty is a match whose roster has no players: nothing to sign.
var ErrEmpty = errors.New("the match has no players")

// Builder builds and caches signed rosters.
type Builder struct {
	Players Players
	Names   Names
	// Owned and ItemPrefix fill owned_items. With either unset every list is empty, which a
	// game reads as "starter items only".
	Owned      Owned
	ItemPrefix string
	Signer     Signer
	Now        func() time.Time

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	envelope json.RawMessage
	at       time.Time
}

// Signed answers the signed envelope for matchID, from the cache when it is fresh.
func (b *Builder) Signed(ctx context.Context, matchID string) (json.RawMessage, error) {
	now := time.Now
	if b.Now != nil {
		now = b.Now
	}
	b.mu.Lock()
	if c, ok := b.cache[matchID]; ok && now().Sub(c.at) < CacheFor {
		b.mu.Unlock()
		return c.envelope, nil
	}
	b.mu.Unlock()

	players, err := b.Players.Players(ctx, matchID)
	if err != nil {
		return nil, fmt.Errorf("read the match's players: %w", err)
	}
	if len(players) == 0 {
		return nil, ErrEmpty
	}
	members := make([]allocation.RosterMember, len(players))
	for i, p := range players {
		members[i] = allocation.RosterMember{PlayerID: p, Loadout: []string{}, OwnedItems: []string{}}
	}

	var wg sync.WaitGroup
	errs := make([]error, len(players)+1)
	for i := range members {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name, err := b.Names.DisplayName(ctx, members[i].PlayerID)
			members[i].DisplayName, errs[i] = name, err
		}(i)
	}
	var owned map[string][]string
	if b.Owned != nil && b.ItemPrefix != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			owned, errs[len(players)] = b.Owned.OwnedItems(ctx, players, b.ItemPrefix)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("gather the roster: %w", err)
	}
	for i := range members {
		if items := owned[members[i].PlayerID]; items != nil {
			members[i].OwnedItems = items
		}
	}

	envelope, err := b.Signer.SignRoster(ctx, matchID, members)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.cache == nil {
		b.cache = map[string]cached{}
	}
	for id, c := range b.cache { // forget old matches as new ones arrive
		if now().Sub(c.at) >= CacheFor {
			delete(b.cache, id)
		}
	}
	b.cache[matchID] = cached{envelope: envelope, at: now()}
	b.mu.Unlock()
	return envelope, nil
}
