package ratelimit

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/sharedlimit"
)

// memStore is a sharedlimit.Store with no refill, enough to tell the shared bucket from
// the local one: it counts every charge per key and can be switched off.
type memStore struct {
	mu    sync.Mutex
	used  map[string]float64
	down  bool
	calls int
}

func (m *memStore) Take(_ context.Context, key string, b sharedlimit.Bucket, cost float64, check bool) (time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.down {
		return 0, errors.New("valkey down")
	}
	if m.used == nil {
		m.used = map[string]float64{}
	}
	if check && b.Burst-m.used[key] < cost {
		return time.Second, nil
	}
	m.used[key] += cost
	return 0, nil
}

// Two copies of the gateway sharing a store share the per-IP burst: a client that spends
// it on one copy is refused by the other, with the same 429 the in-process limit writes.
func TestSharedLimitHoldsAcrossCopies(t *testing.T) {
	store := &memStore{}
	copyA, copyB := New(0, 2), New(0, 2)
	copyA.Share(sharedlimit.New(store, "rl:test:general:", sharedlimit.Options{}), time.Minute)
	copyB.Share(sharedlimit.New(store, "rl:test:general:", sharedlimit.Options{}), time.Minute)
	a, b := copyA.Wrap(ok), copyB.Wrap(ok)

	if rr := request(a, "10.0.0.1:1"); rr.Code != http.StatusOK {
		t.Fatalf("first on A: %d", rr.Code)
	}
	if rr := request(b, "10.0.0.1:2"); rr.Code != http.StatusOK {
		t.Fatalf("second on B: %d", rr.Code)
	}
	rr := request(a, "10.0.0.1:3")
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("third on A: %d, want 429 (the burst of 2 was spent across both copies)", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want the COM-5 body", ct)
	}
	if ra := rr.Header().Get("Retry-After"); ra != "" {
		t.Errorf("Retry-After = %q; the in-process limit sends none, so neither does the shared one", ra)
	}
	if store.used["rl:test:general:10.0.0.1"] != 2 {
		t.Errorf("store = %v, want the client IP under the class prefix", store.used)
	}
}

// While the store is down each copy enforces its own in-process bucket: a failure is
// never an admission past the local limit.
func TestSharedLimitFallsBackToTheLocalBucket(t *testing.T) {
	store := &memStore{down: true}
	rl := New(0, 1)
	rl.Share(sharedlimit.New(store, "p:", sharedlimit.Options{}), time.Minute)
	h := rl.Wrap(ok)
	if rr := request(h, "10.0.0.1:1"); rr.Code != http.StatusOK {
		t.Fatalf("first: %d, want 200 from the local bucket", rr.Code)
	}
	if rr := request(h, "10.0.0.1:1"); rr.Code != http.StatusTooManyRequests {
		t.Errorf("second: %d, want 429 from the local bucket (burst 1)", rr.Code)
	}
	if store.calls != 1 {
		t.Errorf("store called %d times, want 1 (then the cooldown)", store.calls)
	}
}
