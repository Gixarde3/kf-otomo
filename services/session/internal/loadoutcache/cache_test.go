package loadoutcache

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"
	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

// testCache returns a Cache on the Valkey SESSION_TEST_VALKEY_URL names, or skips the
// test when it is unset (the same variable the presence and rate limit tests use).
func testCache(t *testing.T) *Cache {
	t.Helper()
	url := os.Getenv("SESSION_TEST_VALKEY_URL")
	if url == "" {
		t.Skip("SESSION_TEST_VALKEY_URL is not set; skipping the tests that need Valkey")
	}
	opt, err := valkey.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	opt.DisableCache = true
	vk, err := valkey.NewClient(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(vk.Close)
	return New(vk)
}

// entry returns a loadout for a fresh player and removes its cache entry afterwards.
func entry(t *testing.T, c *Cache, revision int) store.Loadout {
	t.Helper()
	l := store.Loadout{
		PlayerID:      uuid.NewV7(),
		SchemaVersion: 1,
		Document:      json.RawMessage(`{"schema_version":1,"revision":1,"identity":{},"slots":{},"stats":{}}`),
		Revision:      revision,
		UpdatedAt:     time.Now().UTC().Truncate(time.Microsecond),
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Delete(ctx, l.PlayerID, l.SchemaVersion)
	})
	return l
}

func TestAnEntryRoundTrips(t *testing.T) {
	c := testCache(t)
	l := entry(t, c, 3)

	if _, ok, err := c.Get(t.Context(), l.PlayerID, l.SchemaVersion); err != nil || ok {
		t.Fatalf("read before any write = ok %v, %v; want a miss", ok, err)
	}
	if err := c.Set(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	got, ok, err := c.Get(t.Context(), l.PlayerID, l.SchemaVersion)
	if err != nil || !ok {
		t.Fatalf("read after write = ok %v, %v; want a hit", ok, err)
	}
	if got.Revision != 3 || string(got.Document) != string(l.Document) || !got.UpdatedAt.Equal(l.UpdatedAt) {
		t.Fatalf("round trip changed the loadout: got %+v, want %+v", got, l)
	}
}

func TestAnOlderRevisionNeverReplacesANewerOne(t *testing.T) {
	c := testCache(t)
	newer := entry(t, c, 4)
	older := newer
	older.Revision = 3

	if err := c.Set(t.Context(), newer); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(t.Context(), older); err != nil { // a slow write-through arriving late
		t.Fatal(err)
	}
	got, _, _ := c.Get(t.Context(), newer.PlayerID, newer.SchemaVersion)
	if got.Revision != 4 {
		t.Fatalf("cache holds revision %d after a late write of 3; want 4", got.Revision)
	}
}

func TestANewerRevisionReplacesAnOlderOne(t *testing.T) {
	c := testCache(t)
	l := entry(t, c, 1)
	if err := c.Set(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	l.Revision = 2
	if err := c.Set(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	got, _, _ := c.Get(t.Context(), l.PlayerID, l.SchemaVersion)
	if got.Revision != 2 {
		t.Fatalf("cache holds revision %d; want 2", got.Revision)
	}
}

func TestEntriesExpire(t *testing.T) {
	c := testCache(t)
	l := entry(t, c, 1)
	if err := c.Set(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	ttl, err := c.vk.Do(t.Context(), c.vk.B().Ttl().Key(entryKey(l.PlayerID, l.SchemaVersion)).Build()).AsInt64()
	if err != nil || ttl <= 0 || ttl > int64(TTL/time.Second) {
		t.Fatalf("entry TTL = %d, %v; want between 1 and %d seconds", ttl, err, int64(TTL/time.Second))
	}
}

func TestADamagedEntryIsDroppedAndTreatedAsAMiss(t *testing.T) {
	c := testCache(t)
	l := entry(t, c, 1)
	key := entryKey(l.PlayerID, l.SchemaVersion)
	// A revision far ahead of anything real, with a document that is not JSON: if it were
	// kept, no genuine write could ever replace it.
	err := c.vk.Do(t.Context(), c.vk.B().Hset().Key(key).
		FieldValue().FieldValue("revision", "999").FieldValue("document", "{not json").
		FieldValue("updated_at", "yesterday").Build()).Error()
	if err != nil {
		t.Fatal(err)
	}

	if _, ok, err := c.Get(t.Context(), l.PlayerID, l.SchemaVersion); err != nil || ok {
		t.Fatalf("read of a damaged entry = ok %v, %v; want a clean miss", ok, err)
	}
	if err := c.Set(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := c.Get(t.Context(), l.PlayerID, l.SchemaVersion); !ok || got.Revision != 1 {
		t.Fatalf("after the damaged entry was dropped, a normal write = %+v, ok %v; want revision 1 cached", got, ok)
	}
}

func TestDeleteForcesARebuild(t *testing.T) {
	c := testCache(t)
	l := entry(t, c, 2)
	if err := c.Set(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(t.Context(), l.PlayerID, l.SchemaVersion); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := c.Get(t.Context(), l.PlayerID, l.SchemaVersion); ok {
		t.Fatal("entry still present after Delete")
	}
}
