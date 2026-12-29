package loadoutcache

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

// Source is the durable store: *store.DB.
type Source interface {
	GetLoadout(ctx context.Context, playerID uuid.UUID, schemaVersion int) (store.Loadout, error)
	PutLoadout(ctx context.Context, playerID uuid.UUID, schemaVersion, expectedRevision int, document json.RawMessage) (store.Loadout, error)
	ExpireLoadout(ctx context.Context, playerID uuid.UUID, schemaVersion int, cutoff time.Time) (bool, error)
}

// Backend is the cache: *Cache. Repo takes it as an interface so the rules below can be
// tested without a running Valkey, including with a Valkey that is failing.
type Backend interface {
	Get(ctx context.Context, player uuid.UUID, schemaVersion int) (store.Loadout, bool, error)
	Set(ctx context.Context, l store.Loadout) error
	Delete(ctx context.Context, player uuid.UUID, schemaVersion int) error
}

// Repo is loadout storage with the cache in front of Postgres.
//
// The rules:
//   - Postgres is the truth. Valkey being down, empty or wrong never fails a read or
//     loses a write; it only makes reads slower.
//   - A read that finds no entry rebuilds it from Postgres. Flushing Valkey therefore
//     needs no repair step.
//   - A write goes to Postgres first. Only after Postgres accepts it is the cache told,
//     and the cache refuses anything older than what it holds, so racing writers cannot
//     leave an old revision behind a newer one.
//   - Nothing is cached for a player with no loadout. A missing loadout is the normal
//     state of a new player, and Postgres answers that cheaply.
type Repo struct {
	src   Source
	cache Backend
	log   *slog.Logger
	now   func() time.Time
}

// NewRepo returns a Repo reading and writing src through cache.
func NewRepo(src Source, cache Backend, log *slog.Logger) *Repo {
	return &Repo{src: src, cache: cache, log: log, now: time.Now}
}

// IsExpired reports whether l, last saved at l.UpdatedAt, has outlived lifetime at now. A
// zero lifetime never expires. It is the same test ExpireLoadout applies in Postgres: a
// loadout is expired once lifetime has passed since it was last saved.
func IsExpired(l store.Loadout, lifetime time.Duration, now time.Time) bool {
	return lifetime > 0 && !l.UpdatedAt.Add(lifetime).After(now)
}

// GetLive is Get for a game whose loadouts have a lifetime (the rules' lifetime_seconds):
// a loadout that has outlived it is reported as store.ErrLoadoutNotFound, exactly as if
// the player had never saved one. It does not delete anything, so a read never writes;
// the next save does that (PutLive). A zero lifetime behaves as Get.
func (r *Repo) GetLive(ctx context.Context, player uuid.UUID, schemaVersion int, lifetime time.Duration) (store.Loadout, error) {
	l, err := r.Get(ctx, player, schemaVersion)
	if err != nil {
		return store.Loadout{}, err
	}
	if IsExpired(l, lifetime, r.now()) {
		return store.Loadout{}, store.ErrLoadoutNotFound
	}
	return l, nil
}

// GetFreshLive is GetFresh with the lifetime applied as GetLive does. The match-start
// reader uses it: it must see the revision a player last saved, and must see nothing for
// a loadout that has expired.
func (r *Repo) GetFreshLive(ctx context.Context, player uuid.UUID, schemaVersion int, lifetime time.Duration) (store.Loadout, error) {
	l, err := r.GetFresh(ctx, player, schemaVersion)
	if err != nil {
		return store.Loadout{}, err
	}
	if IsExpired(l, lifetime, r.now()) {
		return store.Loadout{}, store.ErrLoadoutNotFound
	}
	return l, nil
}

// PutLive is Put for a game whose loadouts have a lifetime. A stored loadout that has
// outlived it is removed first (audited, and dropped from the cache), so the save is
// then judged against an empty slot: a first save (expected revision 0) succeeds and
// starts again at revision 1, and a save that names the dead loadout's revision is refused
// as not found, which tells the client to read again and find nothing. A zero lifetime
// behaves as Put.
//
// Only a row that is still old enough is removed, in one statement in Postgres, so a
// save from another device that lands in between keeps its loadout and this save is
// then refused as stale in the usual way.
func (r *Repo) PutLive(ctx context.Context, player uuid.UUID, schemaVersion, expectedRevision int, document json.RawMessage, lifetime time.Duration) (store.Loadout, error) {
	if lifetime > 0 {
		expired, err := r.src.ExpireLoadout(ctx, player, schemaVersion, r.now().Add(-lifetime))
		if err != nil {
			return store.Loadout{}, err
		}
		if expired {
			r.dropEntry(ctx, player, schemaVersion)
		}
	}
	return r.Put(ctx, player, schemaVersion, expectedRevision, document)
}

// dropEntry deletes the player's cache entry and never fails the caller. It is for the
// moments a loadout's history restarts, where an entry left behind would outrank the
// new loadout (the cache refuses revisions older than the one it holds). If Valkey
// cannot be reached the entry may survive until its TTL ends; GetFresh is the way around
// it, and a loadout that has expired is reported as not found whatever the cache holds.
func (r *Repo) dropEntry(ctx context.Context, player uuid.UUID, schemaVersion int) {
	if err := r.cache.Delete(ctx, player, schemaVersion); err != nil {
		r.log.Warn("loadout cache entry could not be dropped when the loadout restarted; it may be stale until it expires",
			slog.String("player", player.String()), slog.Any("error", err))
	}
}

// Get returns the player's loadout, from the cache when it has one and otherwise from
// Postgres (filling the cache). store.ErrLoadoutNotFound means nothing is saved yet.
func (r *Repo) Get(ctx context.Context, player uuid.UUID, schemaVersion int) (store.Loadout, error) {
	l, ok, err := r.cache.Get(ctx, player, schemaVersion)
	if err != nil {
		r.log.Warn("loadout cache read failed; reading Postgres", slog.Any("error", err))
	} else if ok {
		return l, nil
	}
	return r.GetFresh(ctx, player, schemaVersion)
}

// GetFresh reads Postgres and refreshes the cache from what it found. Use it where a
// stale answer would be wrong rather than just slow, which is the game server reading the
// loadout at match start: it must see exactly the revision a client last saved.
func (r *Repo) GetFresh(ctx context.Context, player uuid.UUID, schemaVersion int) (store.Loadout, error) {
	l, err := r.src.GetLoadout(ctx, player, schemaVersion)
	if err != nil {
		return store.Loadout{}, err
	}
	r.fill(ctx, l)
	return l, nil
}

// Put saves document against expectedRevision, with the meaning and errors of
// store.DB.PutLoadout, and writes the result through to the cache.
//
// When the write is refused as stale, the loadout the refusal carries is also put in the
// cache: the caller's revision was behind, so the cache may be as well.
func (r *Repo) Put(ctx context.Context, player uuid.UUID, schemaVersion, expectedRevision int, document json.RawMessage) (store.Loadout, error) {
	l, err := r.src.PutLoadout(ctx, player, schemaVersion, expectedRevision, document)
	if err != nil {
		var conflict *store.LoadoutConflictError
		if errors.As(err, &conflict) {
			r.fill(ctx, conflict.Current)
		}
		return store.Loadout{}, err
	}
	if expectedRevision == 0 {
		// A first save means Postgres held no loadout, so an entry in the cache belongs
		// to one that no longer exists (it expired, or was removed). Revisions start
		// again at 1, which the cache would refuse as older than that entry.
		r.dropEntry(ctx, player, schemaVersion)
	}
	r.fill(ctx, l)
	return l, nil
}

// fill puts l in the cache and never fails the caller: the loadout is already safe in
// Postgres. If the cache cannot be written, the entry it holds may now be older than
// Postgres, so it is deleted; if that fails too, the old entry is served until its TTL
// ends or the next successful write replaces it, and GetFresh is the way around it.
func (r *Repo) fill(ctx context.Context, l store.Loadout) {
	err := r.cache.Set(ctx, l)
	if err == nil {
		return
	}
	r.log.Warn("loadout cache write failed; dropping the entry",
		slog.String("player", l.PlayerID.String()), slog.Any("error", err))
	if err := r.cache.Delete(ctx, l.PlayerID, l.SchemaVersion); err != nil {
		r.log.Warn("loadout cache entry could not be dropped; it may be stale until it expires",
			slog.String("player", l.PlayerID.String()), slog.Any("error", err))
	}
}
