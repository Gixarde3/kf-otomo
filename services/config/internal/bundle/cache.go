package bundle

import (
	"strconv"
	"sync"
)

// DefaultCacheBytes is how many bytes of assembled artefacts the cache holds by
// default. It is deliberately small next to the 512 MiB ceiling: a bundle is a config
// release, so the expected size is kilobytes, and the budget is here to stop a
// pathological release from turning the cache into a memory leak. A bundle larger than
// the budget is still cached — for its validator only, not its bytes (see Put).
const DefaultCacheBytes = 64 << 20

// Cache keeps the most recently built bundle per release, so a game server that polls
// the route gets a 304 from the cached validator without the service re-assembling and
// re-hashing every document.
//
// It is an optimisation, not a correctness mechanism: Build is deterministic, so a miss
// produces the same bytes and the same ETag as the entry it would have found. That is
// what makes eviction harmless. A nil *Cache is valid and caches nothing, which is what
// a test or a half-wired server gets.
//
// Safe for concurrent use.
type Cache struct {
	mu    sync.Mutex
	max   int64
	used  int64
	order []string // keys, least recently used first
	byKey map[string]Built
}

// NewCache returns a cache holding at most maxBodyBytes of artefact bytes. A
// non-positive budget means validators only: no body is ever retained.
func NewCache(maxBodyBytes int64) *Cache {
	if maxBodyBytes < 0 {
		maxBodyBytes = 0
	}
	return &Cache{max: maxBodyBytes, byKey: make(map[string]Built)}
}

// Key is the cache key for one release. The revision is part of it so a release whose
// server content changed — which cannot happen, because releases are immutable, but
// which a future repair migration could cause — could never be served from a stale
// entry.
func Key(releaseID int64, revision string) string {
	return strconv.FormatInt(releaseID, 10) + "-" + revision
}

// Lookup returns the cached bundle for key, if any. A hit moves the entry to the most
// recently used end. The returned Built's Body may be nil: the validator was cached but
// the body did not fit the budget, and the caller must rebuild it to answer a 200.
func (c *Cache) Lookup(key string) (Built, bool) {
	if c == nil {
		return Built{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	b, ok := c.byKey[key]
	if !ok {
		return Built{}, false
	}
	c.touch(key)
	return b, true
}

// Put stores b under key. The validator is always kept; the body is dropped when it is
// larger than the whole budget, because an artefact that cannot share the cache with
// anything else is not worth evicting everything else for — and conditional requests,
// which are the common case, only need the validator.
func (c *Cache) Put(key string, b Built) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if old, ok := c.byKey[key]; ok {
		c.used -= int64(len(old.Body))
		c.remove(key)
	}
	if int64(len(b.Body)) > c.max {
		b.Body = nil
	}
	for c.used+int64(len(b.Body)) > c.max && len(c.order) > 0 {
		oldest := c.order[0]
		c.used -= int64(len(c.byKey[oldest].Body))
		c.remove(oldest)
	}
	c.byKey[key] = b
	c.used += int64(len(b.Body))
	c.order = append(c.order, key)
}

// Len reports how many entries the cache holds. It exists for tests and for a log line.
func (c *Cache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.byKey)
}

// touch moves key to the most recently used end of the order.
func (c *Cache) touch(key string) {
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			c.order = append(c.order, key)
			return
		}
	}
}

// remove drops key from both the map and the order. The caller holds the lock.
func (c *Cache) remove(key string) {
	delete(c.byKey, key)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}
