package api

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/sharedlimit"
)

// limitStore is a sharedlimit.Store with no refill, which can be switched off.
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
		return 1500 * time.Millisecond, nil
	}
	m.used[key] += cost
	return 0, nil
}

// Two copies of Auth over one store share an address's provider budget, with the same
// rate and burst as the in-process bucket.
func TestProviderLimitIsSharedAcrossCopies(t *testing.T) {
	store := &limitStore{}
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	a, b := NewProviderLimiter(60, 2), NewProviderLimiter(60, 2)
	a.Share(sharedlimit.New(store, "rl:auth:provider:", sharedlimit.Options{}))
	b.Share(sharedlimit.New(store, "rl:auth:provider:", sharedlimit.Options{}))

	if ok, _ := a.AllowShared(ctx, "k", now); !ok {
		t.Fatal("first refused")
	}
	if ok, _ := b.AllowShared(ctx, "k", now); !ok {
		t.Fatal("second refused")
	}
	ok, wait := a.AllowShared(ctx, "k", now)
	if ok || wait != 1500*time.Millisecond {
		t.Fatalf("third: ok=%v wait=%v, want refused with the store's wait", ok, wait)
	}
	// The in-process buckets were never charged: each still has its whole burst.
	if ok, _ := a.Allow("k", now); !ok {
		t.Error("the local bucket was charged while the store answered")
	}
}

// With the store down the in-process bucket decides, and still refuses past the burst.
func TestProviderLimitFallsBackToTheLocalBucket(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	l := NewProviderLimiter(60, 2)
	l.Share(sharedlimit.New(&limitStore{down: true}, "p:", sharedlimit.Options{}))
	for i := range 2 {
		if ok, _ := l.AllowShared(ctx, "k", now); !ok {
			t.Fatalf("request %d refused", i)
		}
	}
	if ok, wait := l.AllowShared(ctx, "k", now); ok || wait <= 0 {
		t.Errorf("third with Valkey down: ok=%v wait=%v, want the local bucket's refusal", ok, wait)
	}
}
