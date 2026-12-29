package loadoutcache

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

type rowKey struct {
	player  uuid.UUID
	version int
}

// memSource is a stand-in for Postgres with the same rules as store.DB.PutLoadout: a
// first save is revision 1, a later save must name the current revision, and a refused
// save carries the current loadout.
type memSource struct {
	rows    map[rowKey]store.Loadout
	gets    int
	puts    int
	expires int
	now     func() time.Time // stamps UpdatedAt, so a test can age a loadout
}

func newMemSource() *memSource {
	return &memSource{rows: map[rowKey]store.Loadout{}, now: time.Now}
}

// ExpireLoadout removes the row only if it was last saved at or before cutoff, as the
// store does in one statement.
func (s *memSource) ExpireLoadout(_ context.Context, p uuid.UUID, v int, cutoff time.Time) (bool, error) {
	s.expires++
	cur, ok := s.rows[rowKey{p, v}]
	if !ok || cur.UpdatedAt.After(cutoff) {
		return false, nil
	}
	delete(s.rows, rowKey{p, v})
	return true, nil
}

func (s *memSource) GetLoadout(_ context.Context, p uuid.UUID, v int) (store.Loadout, error) {
	s.gets++
	l, ok := s.rows[rowKey{p, v}]
	if !ok {
		return store.Loadout{}, store.ErrLoadoutNotFound
	}
	return l, nil
}

func (s *memSource) PutLoadout(_ context.Context, p uuid.UUID, v, expected int, doc json.RawMessage) (store.Loadout, error) {
	s.puts++
	cur, exists := s.rows[rowKey{p, v}]
	switch {
	case expected == 0 && exists, expected > 0 && exists && cur.Revision != expected:
		return store.Loadout{}, &store.LoadoutConflictError{Current: cur}
	case expected > 0 && !exists:
		return store.Loadout{}, store.ErrLoadoutNotFound
	}
	l := store.Loadout{PlayerID: p, SchemaVersion: v, Document: doc, Revision: cur.Revision + 1, UpdatedAt: s.now().UTC()}
	s.rows[rowKey{p, v}] = l
	return l, nil
}

// memCache is a stand-in for Valkey with the same refusal of older revisions as
// setrev.lua. The errors make it fail on demand.
type memCache struct {
	entries map[rowKey]store.Loadout
	getErr  error
	setErr  error
	delErr  error
	gets    int
	sets    int
	dels    int
}

func newMemCache() *memCache { return &memCache{entries: map[rowKey]store.Loadout{}} }

func (c *memCache) Get(_ context.Context, p uuid.UUID, v int) (store.Loadout, bool, error) {
	c.gets++
	if c.getErr != nil {
		return store.Loadout{}, false, c.getErr
	}
	l, ok := c.entries[rowKey{p, v}]
	return l, ok, nil
}

func (c *memCache) Set(_ context.Context, l store.Loadout) error {
	c.sets++
	if c.setErr != nil {
		return c.setErr
	}
	if cur, ok := c.entries[rowKey{l.PlayerID, l.SchemaVersion}]; ok && cur.Revision >= l.Revision {
		return nil
	}
	c.entries[rowKey{l.PlayerID, l.SchemaVersion}] = l
	return nil
}

func (c *memCache) Delete(_ context.Context, p uuid.UUID, v int) error {
	c.dels++
	if c.delErr != nil {
		return c.delErr
	}
	delete(c.entries, rowKey{p, v})
	return nil
}

func newTestRepo() (*Repo, *memSource, *memCache) {
	src, cache := newMemSource(), newMemCache()
	return NewRepo(src, cache, slog.New(slog.NewTextHandler(io.Discard, nil))), src, cache
}

func doc(primary string) json.RawMessage {
	return json.RawMessage(`{"schema_version":1,"revision":0,"identity":{},"slots":{"primary":"` + primary + `"},"stats":{}}`)
}

func TestSecondReadComesFromTheCache(t *testing.T) {
	r, src, _ := newTestRepo()
	p := uuid.NewV7()
	if _, err := src.PutLoadout(t.Context(), p, 1, 0, doc("sword")); err != nil {
		t.Fatal(err)
	}

	first, err := r.Get(t.Context(), p, 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Get(t.Context(), p, 1)
	if err != nil {
		t.Fatal(err)
	}
	if src.gets != 1 {
		t.Fatalf("Postgres was read %d times for two reads; want 1 (the second is a cache hit)", src.gets)
	}
	if first.Revision != second.Revision || string(first.Document) != string(second.Document) {
		t.Fatalf("the cached read differs from the first: %+v vs %+v", second, first)
	}
}

func TestAnEmptyCacheIsRebuiltFromPostgres(t *testing.T) {
	r, _, cache := newTestRepo()
	p := uuid.NewV7()
	saved, err := r.Put(t.Context(), p, 1, 0, doc("sword"))
	if err != nil {
		t.Fatal(err)
	}

	cache.entries = map[rowKey]store.Loadout{} // Valkey was flushed or restarted

	got, err := r.Get(t.Context(), p, 1)
	if err != nil || got.Revision != saved.Revision || string(got.Document) != string(saved.Document) {
		t.Fatalf("read after a flush = %+v, %v; want the saved loadout %+v", got, err, saved)
	}
	if _, ok := cache.entries[rowKey{p, 1}]; !ok {
		t.Fatal("the read did not put the loadout back in the cache")
	}
}

func TestASaveIsWrittenThroughToTheCache(t *testing.T) {
	r, src, cache := newTestRepo()
	p := uuid.NewV7()

	saved, err := r.Put(t.Context(), p, 1, 0, doc("sword"))
	if err != nil || saved.Revision != 1 {
		t.Fatalf("first save = %+v, %v; want revision 1", saved, err)
	}
	if got := cache.entries[rowKey{p, 1}]; got.Revision != 1 {
		t.Fatalf("cache holds revision %d after the first save; want 1", got.Revision)
	}

	if _, err := r.Put(t.Context(), p, 1, 1, doc("bow")); err != nil {
		t.Fatal(err)
	}
	before := src.gets
	got, err := r.Get(t.Context(), p, 1)
	if err != nil || got.Revision != 2 {
		t.Fatalf("read after the second save = %+v, %v; want revision 2", got, err)
	}
	if src.gets != before {
		t.Fatal("the read after a save went to Postgres; it should have been a cache hit")
	}
}

func TestARefusedSaveIsReportedAndRefreshesTheCache(t *testing.T) {
	r, src, cache := newTestRepo()
	p := uuid.NewV7()
	// Someone else saved twice behind this cache's back, so it holds nothing newer than 1.
	first, _ := src.PutLoadout(t.Context(), p, 1, 0, doc("sword"))
	cache.entries[rowKey{p, 1}] = first
	if _, err := src.PutLoadout(t.Context(), p, 1, 1, doc("bow")); err != nil {
		t.Fatal(err)
	}

	_, err := r.Put(t.Context(), p, 1, 1, doc("staff")) // stale: names revision 1, now at 2
	var conflict *store.LoadoutConflictError
	if !errors.As(err, &conflict) || conflict.Current.Revision != 2 {
		t.Fatalf("stale save error = %v; want a conflict carrying revision 2", err)
	}
	if got := cache.entries[rowKey{p, 1}]; got.Revision != 2 {
		t.Fatalf("cache holds revision %d after the refusal; want 2 (the refusal proves it was stale)", got.Revision)
	}
}

func TestAMissingLoadoutIsNotCached(t *testing.T) {
	r, src, cache := newTestRepo()
	p := uuid.NewV7()

	for range 2 {
		if _, err := r.Get(t.Context(), p, 1); !errors.Is(err, store.ErrLoadoutNotFound) {
			t.Fatalf("read of a player with no loadout = %v; want ErrLoadoutNotFound", err)
		}
	}
	if cache.sets != 0 {
		t.Fatalf("the cache was written %d times for a missing loadout; want 0", cache.sets)
	}
	if src.gets != 2 {
		t.Fatalf("Postgres was read %d times; want 2 (nothing is cached for a missing loadout)", src.gets)
	}
}

func TestReadsSurviveADeadCache(t *testing.T) {
	r, src, cache := newTestRepo()
	p := uuid.NewV7()
	if _, err := src.PutLoadout(t.Context(), p, 1, 0, doc("sword")); err != nil {
		t.Fatal(err)
	}
	cache.getErr = errors.New("connection refused")
	cache.setErr = errors.New("connection refused")
	cache.delErr = errors.New("connection refused")

	got, err := r.Get(t.Context(), p, 1)
	if err != nil || got.Revision != 1 {
		t.Fatalf("read with Valkey down = %+v, %v; want the Postgres loadout", got, err)
	}
}

func TestSavesSurviveADeadCache(t *testing.T) {
	r, src, cache := newTestRepo()
	p := uuid.NewV7()
	cache.getErr = errors.New("connection refused")
	cache.setErr = errors.New("connection refused")
	cache.delErr = errors.New("connection refused")

	saved, err := r.Put(t.Context(), p, 1, 0, doc("sword"))
	if err != nil || saved.Revision != 1 {
		t.Fatalf("save with Valkey down = %+v, %v; want it stored", saved, err)
	}
	if stored := src.rows[rowKey{p, 1}]; stored.Revision != 1 {
		t.Fatal("the save did not reach Postgres")
	}
}

func TestAFailedCacheWriteDropsTheOldEntry(t *testing.T) {
	r, _, cache := newTestRepo()
	p := uuid.NewV7()
	if _, err := r.Put(t.Context(), p, 1, 0, doc("sword")); err != nil {
		t.Fatal(err)
	}

	cache.setErr = errors.New("timeout")
	if _, err := r.Put(t.Context(), p, 1, 1, doc("bow")); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.entries[rowKey{p, 1}]; ok {
		t.Fatal("revision 1 is still cached after revision 2 could not be written; it must be dropped")
	}
}

func TestGetFreshSeesPastAStaleEntry(t *testing.T) {
	r, src, cache := newTestRepo()
	p := uuid.NewV7()
	old, _ := src.PutLoadout(t.Context(), p, 1, 0, doc("sword"))
	cache.entries[rowKey{p, 1}] = old
	if _, err := src.PutLoadout(t.Context(), p, 1, 1, doc("bow")); err != nil { // the cache missed this
		t.Fatal(err)
	}

	if got, _ := r.Get(t.Context(), p, 1); got.Revision != 1 {
		t.Fatalf("Get = revision %d; this test expects the stale entry to be served", got.Revision)
	}
	got, err := r.GetFresh(t.Context(), p, 1)
	if err != nil || got.Revision != 2 {
		t.Fatalf("GetFresh = %+v, %v; want revision 2 from Postgres", got, err)
	}
	if cache.entries[rowKey{p, 1}].Revision != 2 {
		t.Fatal("GetFresh did not repair the stale cache entry")
	}
}

func TestSchemaVersionsAreCachedSeparately(t *testing.T) {
	r, _, _ := newTestRepo()
	p := uuid.NewV7()
	if _, err := r.Put(t.Context(), p, 1, 0, doc("sword")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(t.Context(), p, 2); !errors.Is(err, store.ErrLoadoutNotFound) {
		t.Fatalf("read of version 2 = %v; want ErrLoadoutNotFound (only version 1 was saved)", err)
	}
}

// clock returns a settable time for a Repo and its source to share.
type clock struct{ t time.Time }

func (c *clock) Now() time.Time { return c.t }

func newClockedRepo() (*Repo, *memSource, *memCache, *clock) {
	r, src, cache := newTestRepo()
	c := &clock{t: time.Unix(2_000_000, 0).UTC()}
	r.now, src.now = c.Now, c.Now
	return r, src, cache, c
}

func TestAnExpiredLoadoutReadsAsNotFound(t *testing.T) {
	r, _, _, c := newClockedRepo()
	p := uuid.NewV7()
	if _, err := r.Put(t.Context(), p, 1, 0, doc("sword")); err != nil {
		t.Fatal(err)
	}

	c.t = c.t.Add(30 * time.Minute)
	if _, err := r.GetLive(t.Context(), p, 1, 2*time.Hour); err != nil {
		t.Fatalf("read inside the lifetime = %v, want the loadout", err)
	}

	c.t = c.t.Add(3 * time.Hour)
	if _, err := r.GetLive(t.Context(), p, 1, 2*time.Hour); !errors.Is(err, store.ErrLoadoutNotFound) {
		t.Fatalf("read after the lifetime = %v, want ErrLoadoutNotFound", err)
	}
	if _, err := r.GetFreshLive(t.Context(), p, 1, 2*time.Hour); !errors.Is(err, store.ErrLoadoutNotFound) {
		t.Fatalf("fresh read after the lifetime = %v, want ErrLoadoutNotFound", err)
	}
	if _, err := r.GetLive(t.Context(), p, 1, 0); err != nil {
		t.Fatalf("read with no lifetime = %v, want the loadout: zero means it never expires", err)
	}
}

func TestASaveAfterTheLifetimeStartsAgainAtRevisionOne(t *testing.T) {
	r, src, cache, c := newClockedRepo()
	p := uuid.NewV7()
	r.Put(t.Context(), p, 1, 0, doc("sword"))
	r.Put(t.Context(), p, 1, 1, doc("bow")) // revision 2, and the cache holds it

	c.t = c.t.Add(3 * time.Hour)
	saved, err := r.PutLive(t.Context(), p, 1, 0, doc("dagger"), 2*time.Hour)
	if err != nil || saved.Revision != 1 {
		t.Fatalf("first save after the expiry = %+v, %v; want revision 1", saved, err)
	}
	if got := src.rows[rowKey{p, 1}]; got.Revision != 1 {
		t.Fatalf("Postgres holds revision %d, want 1", got.Revision)
	}
	if got := cache.entries[rowKey{p, 1}]; got.Revision != 1 {
		t.Fatalf("the cache holds revision %d, want 1: the old revision 2 must not outrank the new loadout", got.Revision)
	}
	got, err := r.GetLive(t.Context(), p, 1, 2*time.Hour)
	if err != nil || got.Revision != 1 {
		t.Fatalf("read after the new save = %+v, %v; want revision 1", got, err)
	}
}

func TestALoadoutThatIsNotOldEnoughIsKept(t *testing.T) {
	r, src, cache, c := newClockedRepo()
	p := uuid.NewV7()
	r.Put(t.Context(), p, 1, 0, doc("sword"))
	delsBefore := cache.dels // the first save drops any entry left from an earlier loadout

	c.t = c.t.Add(30 * time.Minute)
	saved, err := r.PutLive(t.Context(), p, 1, 1, doc("bow"), 2*time.Hour)
	if err != nil || saved.Revision != 2 {
		t.Fatalf("save inside the lifetime = %+v, %v; want revision 2", saved, err)
	}
	if src.expires != 1 || cache.dels != delsBefore {
		t.Errorf("expire attempts = %d, cache deletes = %d more; want one attempt that removed nothing",
			src.expires, cache.dels-delsBefore)
	}
}

func TestANamedRevisionForAnExpiredLoadoutIsNotFound(t *testing.T) {
	r, _, _, c := newClockedRepo()
	p := uuid.NewV7()
	r.Put(t.Context(), p, 1, 0, doc("sword"))

	c.t = c.t.Add(3 * time.Hour)
	if _, err := r.PutLive(t.Context(), p, 1, 1, doc("bow"), 2*time.Hour); !errors.Is(err, store.ErrLoadoutNotFound) {
		t.Fatalf("save naming the dead loadout's revision = %v, want ErrLoadoutNotFound", err)
	}
}

func TestAFirstSaveDropsAStaleCacheEntry(t *testing.T) {
	r, _, cache := newTestRepo()
	p := uuid.NewV7()
	// Postgres has nothing, but the cache still holds a loadout that was removed.
	cache.entries[rowKey{p, 1}] = store.Loadout{PlayerID: p, SchemaVersion: 1, Revision: 5, Document: doc("old")}

	saved, err := r.Put(t.Context(), p, 1, 0, doc("new"))
	if err != nil || saved.Revision != 1 {
		t.Fatalf("first save = %+v, %v; want revision 1", saved, err)
	}
	if got := cache.entries[rowKey{p, 1}]; got.Revision != 1 {
		t.Fatalf("the cache holds revision %d, want 1: a first save restarts the revisions", got.Revision)
	}
}

func TestAnExpiredSaveSurvivesACacheThatCannotBeCleared(t *testing.T) {
	r, _, cache, c := newClockedRepo()
	p := uuid.NewV7()
	r.Put(t.Context(), p, 1, 0, doc("sword"))
	c.t = c.t.Add(3 * time.Hour)
	cache.delErr = errors.New("connection refused")

	saved, err := r.PutLive(t.Context(), p, 1, 0, doc("dagger"), 2*time.Hour)
	if err != nil || saved.Revision != 1 {
		t.Fatalf("save with Valkey unable to delete = %+v, %v; want it stored", saved, err)
	}
}
