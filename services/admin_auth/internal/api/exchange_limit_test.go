package api_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/api"
	"github.com/otomo-live/otomo/services/admin_auth/internal/sharedlimit"
)

// limitStore is a sharedlimit.Store with no refill: enough to see which bucket was
// charged. down makes it fail like an unreachable Valkey.
type limitStore struct {
	mu   sync.Mutex
	used map[string]float64
	down bool
}

func (m *limitStore) Take(_ context.Context, key string, b sharedlimit.Bucket, cost float64, check bool) (time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return 0, errors.New("valkey down")
	}
	if m.used == nil {
		m.used = map[string]float64{}
	}
	if check && b.Burst-m.used[key] < cost {
		return 6 * time.Second, nil
	}
	m.used[key] += cost
	return 0, nil
}

// Two copies of admin-auth sharing a store share one budget per address: failures on one
// copy are charged where the other copy looks, so a guesser cannot multiply the budget by
// spreading attempts across copies. The failure cost is the in-process limiter's (1 per
// attempt, 2 more per failure).
func TestExchangeLimitIsSharedAcrossCopies(t *testing.T) {
	store := &limitStore{}
	now := time.Unix(1_800_000_000, 0)
	ctx := context.Background()
	a, b := api.NewExchangeLimiter(10, 6*time.Second), api.NewExchangeLimiter(10, 6*time.Second)
	a.Share(sharedlimit.New(store, "rl:admin_auth:exchange:", sharedlimit.Options{}))
	b.Share(sharedlimit.New(store, "rl:admin_auth:exchange:", sharedlimit.Options{}))

	// Three failed attempts, alternating copies: 3 x (1 + 2) = 9 of the 10 tokens.
	for i, l := range []*api.ExchangeLimiter{a, b, a} {
		if _, ok := l.Allow(ctx, "198.51.100.7", now); !ok {
			t.Fatalf("attempt %d refused", i)
		}
		l.Fail(ctx, "198.51.100.7", now)
	}
	if _, ok := b.Allow(ctx, "198.51.100.7", now); !ok {
		t.Fatal("the tenth token was refused")
	}
	wait, ok := a.Allow(ctx, "198.51.100.7", now)
	if ok || wait <= 0 {
		t.Fatalf("an eleventh token on the other copy: ok=%v wait=%v, want refused with a wait", ok, wait)
	}
	if got := store.used["rl:admin_auth:exchange:198.51.100.7"]; got != 10 {
		t.Errorf("shared bucket charged %v, want 10", got)
	}
}

// With the store down, each copy falls back to its own in-process bucket, which still
// refuses after the burst: an outage is never an open door.
func TestExchangeLimitFallsBackToTheLocalBucket(t *testing.T) {
	store := &limitStore{down: true}
	now := time.Unix(1_800_000_000, 0)
	ctx := context.Background()
	l := api.NewExchangeLimiter(10, 6*time.Second)
	l.Share(sharedlimit.New(store, "p:", sharedlimit.Options{}))
	allowed := 0
	for range 20 {
		if _, ok := l.Allow(ctx, "198.51.100.7", now); ok {
			allowed++
			l.Fail(ctx, "198.51.100.7", now)
		}
	}
	if allowed != 4 {
		t.Errorf("allowed %d failed attempts with Valkey down, want 4 (the local bucket: 10 tokens at 3 each)", allowed)
	}
}
