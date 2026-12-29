package limiter

import (
	"context"
	"testing"
	"time"
)

func TestMemoryRateAndQuota(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 30, 15, 0, time.UTC)
	clock := func() time.Time { return now }
	m := NewMemory(map[Scope]Limit{ScopeBatch: {RatePerMin: 3, DailyQuota: 10}}, clock)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if v, _ := m.Allow(ctx, ScopeBatch, "p", 2); !v.OK {
			t.Fatalf("request %d refused: %+v", i, v)
		}
	}
	v, _ := m.Allow(ctx, ScopeBatch, "p", 1)
	if v.OK || v.Reason != "rate" || v.RetryAfter != 45*time.Second {
		t.Fatalf("fourth request: %+v", v)
	}

	// The next minute: the rate window is fresh, the quota (6 used of 10) is not.
	now = now.Add(time.Minute)
	if v, _ := m.Allow(ctx, ScopeBatch, "p", 4); !v.OK {
		t.Fatalf("a request that fits the quota was refused: %+v", v)
	}
	now = now.Add(time.Minute)
	v, _ = m.Allow(ctx, ScopeBatch, "p", 1)
	if v.OK || v.Reason != "quota" {
		t.Fatalf("over the quota: %+v", v)
	}
	if want := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC).Sub(now); v.RetryAfter != want {
		t.Errorf("retry after %v, want the end of the UTC day (%v)", v.RetryAfter, want)
	}

	// A refused request charged nothing, and another player has a budget of their own.
	if v, _ := m.Allow(ctx, ScopeBatch, "someone-else", 10); !v.OK {
		t.Errorf("another player was refused: %+v", v)
	}
	// Tomorrow is a new day.
	now = now.Add(24 * time.Hour)
	if v, _ := m.Allow(ctx, ScopeBatch, "p", 10); !v.OK {
		t.Errorf("the quota did not reset: %+v", v)
	}
}

func TestMemoryScopesAreIndependent(t *testing.T) {
	m := NewMemory(map[Scope]Limit{ScopeBatch: {1, 1}, ScopeCrash: {1, 1}}, nil)
	ctx := context.Background()
	if v, _ := m.Allow(ctx, ScopeBatch, "p", 1); !v.OK {
		t.Fatal("batch refused")
	}
	if v, _ := m.Allow(ctx, ScopeCrash, "p", 1); !v.OK {
		t.Fatal("a batch must not spend the crash budget")
	}
}

func TestUnknownScopeIsAnError(t *testing.T) {
	m := NewMemory(map[Scope]Limit{}, nil)
	if _, err := m.Allow(context.Background(), ScopeBatch, "p", 1); err == nil {
		t.Error("no error for an unconfigured scope")
	}
}
