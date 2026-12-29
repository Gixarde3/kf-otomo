// Package loadoutcache keeps a fast copy of each player's loadout in Valkey
// (LO-2). Postgres stays the truth (internal/store); this copy can
// be lost at any time and is rebuilt from Postgres on the next read, so nothing here may
// ever be the only place a loadout exists.
//
// Repo is the front door: reads try the cache first and fall back to Postgres, writes go
// to Postgres first and then through to the cache. Cache is the Valkey half of that and
// owns only the loadout:* keys. It shares the connection the event stream uses.
package loadoutcache

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/valkey-io/valkey-go"
	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

// TTL is how long an entry lives after it was last written. Every write refreshes it, so
// a loadout that is being used stays cached and one that is not leaves Valkey on its own.
// It is also the longest a stale entry could outlive a failed invalidation (see Repo.Put),
// which is why it is hours and not days.
const TTL = 6 * time.Hour

// entryKey is loadout:{player_id}:{schema_version}.
func entryKey(player uuid.UUID, schemaVersion int) string {
	return "loadout:" + player.String() + ":" + strconv.Itoa(schemaVersion)
}

//go:embed setrev.lua
var setRevisionScript string

// Cache reads and writes loadout entries in Valkey. Build it with New.
type Cache struct {
	vk  valkey.Client
	set *valkey.Lua
	ttl time.Duration
}

// New returns a Cache on vk, the connection the event stream uses.
func New(vk valkey.Client) *Cache {
	return &Cache{vk: vk, set: valkey.NewLuaScript(setRevisionScript), ttl: TTL}
}

// Get returns the cached loadout, and false when there is no entry. An entry that cannot
// be read back (a missing or malformed member) is deleted and reported as absent, so a
// damaged entry heals instead of being served or blocking a newer write.
func (c *Cache) Get(ctx context.Context, player uuid.UUID, schemaVersion int) (store.Loadout, bool, error) {
	key := entryKey(player, schemaVersion)
	res, err := c.vk.Do(ctx, c.vk.B().Hmget().Key(key).Field("revision", "document", "updated_at").Build()).ToArray()
	if err != nil {
		return store.Loadout{}, false, fmt.Errorf("loadoutcache: read %s: %w", key, err)
	}
	if len(res) != 3 {
		return store.Loadout{}, false, fmt.Errorf("loadoutcache: read %s: got %d members, want 3", key, len(res))
	}
	if res[0].IsNil() && res[1].IsNil() && res[2].IsNil() {
		return store.Loadout{}, false, nil
	}

	l, ok := decode(res, player, schemaVersion)
	if !ok {
		if err := c.Delete(ctx, player, schemaVersion); err != nil {
			return store.Loadout{}, false, err
		}
		return store.Loadout{}, false, nil
	}
	return l, true, nil
}

// decode rebuilds a Loadout from the three members of an entry.
func decode(res []valkey.ValkeyMessage, player uuid.UUID, schemaVersion int) (store.Loadout, bool) {
	revision, err := res[0].AsInt64()
	if err != nil || revision < 1 {
		return store.Loadout{}, false
	}
	document, err := res[1].ToString()
	if err != nil || !json.Valid([]byte(document)) {
		return store.Loadout{}, false
	}
	updated, err := res[2].ToString()
	if err != nil {
		return store.Loadout{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		return store.Loadout{}, false
	}
	return store.Loadout{
		PlayerID:      player,
		SchemaVersion: schemaVersion,
		Document:      json.RawMessage(document),
		Revision:      int(revision),
		UpdatedAt:     at,
	}, true
}

// Set writes l into the cache unless the cache already holds that revision or a newer
// one, and refreshes the entry's TTL when it writes.
func (c *Cache) Set(ctx context.Context, l store.Loadout) error {
	key := entryKey(l.PlayerID, l.SchemaVersion)
	err := c.set.Exec(ctx, c.vk, []string{key}, []string{
		strconv.Itoa(l.Revision),
		string(l.Document),
		l.UpdatedAt.UTC().Format(time.RFC3339Nano),
		strconv.FormatInt(int64(c.ttl/time.Second), 10),
	}).Error()
	if err != nil {
		return fmt.Errorf("loadoutcache: write %s: %w", key, err)
	}
	return nil
}

// Delete removes the player's entry, so the next read rebuilds it from Postgres.
func (c *Cache) Delete(ctx context.Context, player uuid.UUID, schemaVersion int) error {
	key := entryKey(player, schemaVersion)
	if err := c.vk.Do(ctx, c.vk.B().Del().Key(key).Build()).Error(); err != nil {
		return fmt.Errorf("loadoutcache: delete %s: %w", key, err)
	}
	return nil
}
