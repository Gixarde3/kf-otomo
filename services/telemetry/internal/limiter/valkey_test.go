package limiter

import (
	"context"
	"os"
	"testing"
	"time"

	"uuid"
)

// The Lua script and the key layout against a real Valkey. Skips without TELEMETRY_TEST_VALKEY_URL
// (ci/compose.yaml sets it). The same flow was run against an in-process Lua emulator while writing it,
// which found that the client refuses a multi-key command whose keys sit in different slots.
func TestValkeyAllowAgainstARealServer(t *testing.T) {
	url := os.Getenv("TELEMETRY_TEST_VALKEY_URL")
	if url == "" {
		t.Skip("TELEMETRY_TEST_VALKEY_URL not set")
	}
	v, err := NewValkey(url, map[Scope]Limit{ScopeBatch: {RatePerMin: 3, DailyQuota: 10}, ScopeCrash: {RatePerMin: 1, DailyQuota: 1}})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	ctx := context.Background()
	if err := v.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	// A player no other run has used, and a clock a minute from a boundary, so the counters are ours.
	player := uuid.New().String()
	now := time.Date(2026, 11, 20, 10, 30, 15, 0, time.UTC)
	v.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if got, err := v.Allow(ctx, ScopeBatch, player, 2); err != nil || !got.OK {
			t.Fatalf("request %d: %+v %v", i, got, err)
		}
	}
	got, err := v.Allow(ctx, ScopeBatch, player, 1)
	if err != nil || got.OK || got.Reason != "rate" || got.RetryAfter <= 0 || got.RetryAfter > 61*time.Second {
		t.Fatalf("a fourth request in the minute: %+v %v", got, err)
	}
	now = now.Add(time.Minute)
	if got, err := v.Allow(ctx, ScopeBatch, player, 4); err != nil || !got.OK {
		t.Fatalf("a request that fits the quota: %+v %v", got, err)
	}
	now = now.Add(time.Minute)
	if got, err := v.Allow(ctx, ScopeBatch, player, 1); err != nil || got.OK || got.Reason != "quota" {
		t.Fatalf("a request over the quota: %+v %v", got, err)
	}
	// A refused request charges nothing: the quota is 10 and 10 are used, so nothing fits, but a smaller
	// player's budget is untouched, and the crash scope is separate.
	if got, _ := v.Allow(ctx, ScopeBatch, uuid.New().String(), 10); !got.OK {
		t.Errorf("another player: %+v", got)
	}
	if got, _ := v.Allow(ctx, ScopeCrash, player, 1); !got.OK {
		t.Errorf("the crash scope shares the batch budget: %+v", got)
	}
}

// The client dials when it is built, so an unreachable Valkey stops the service at start-up (fail fast, as
// for Postgres); if it ever connects lazily, Allow must still return an error rather than admit the request.
func TestAnUnreachableValkeyIsNeverAnAdmission(t *testing.T) {
	v, err := NewValkey("valkey://127.0.0.1:1/0", map[Scope]Limit{ScopeBatch: {RatePerMin: 3, DailyQuota: 10}})
	if err != nil {
		return // refused at construction
	}
	defer v.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if got, err := v.Allow(ctx, ScopeBatch, "p", 1); err == nil || got.OK {
		t.Fatalf("an unreachable store must be an error, not an admission: %+v %v", got, err)
	}
}
