package sharedlimit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"
)

// The script against a real Valkey. Skips unless the service's *_TEST_VALKEY_URL
// (valkeyTestEnv, set in the service's own testenv_test.go) names one; ci/compose.yaml
// sets it.
func realStore(t *testing.T) (*Valkey, valkey.Client) {
	t.Helper()
	url := os.Getenv(valkeyTestEnv)
	if url == "" {
		t.Skip(valkeyTestEnv + " is not set; skipping the tests that need Valkey")
	}
	opt, err := valkey.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	opt.DisableCache = true
	c, err := valkey.NewClient(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return NewWithClient(c), c
}

// freshKey is a key no other run has used, removed afterwards.
func freshKey(t *testing.T, c valkey.Client) string {
	t.Helper()
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	k := "rl:sharedlimit-test:" + hex.EncodeToString(b)
	t.Cleanup(func() { c.Do(context.Background(), c.B().Del().Key(k).Build()) })
	return k
}

func TestValkeyTokenBucket(t *testing.T) {
	v, c := realStore(t)
	ctx := context.Background()
	key := freshKey(t, c)
	b := Bucket{Burst: 2, PerSecond: 10}

	for i := range 2 {
		if w, err := v.Take(ctx, key, b, 1, true); err != nil || w != 0 {
			t.Fatalf("request %d: %v %v, want admitted", i, w, err)
		}
	}
	w, err := v.Take(ctx, key, b, 1, true)
	if err != nil || w <= 0 || w > 100*time.Millisecond {
		t.Fatalf("third request: wait %v %v, want refused for at most 100ms (10 a second)", w, err)
	}
	// The key lives until the bucket would be full again, plus a second.
	ttl, err := c.Do(ctx, c.B().Pttl().Key(key).Build()).AsInt64()
	if err != nil || ttl <= 0 || ttl > 1300 {
		t.Errorf("PTTL = %d %v, want about 1.2s", ttl, err)
	}
	time.Sleep(150 * time.Millisecond)
	if w, err := v.Take(ctx, key, b, 1, true); err != nil || w != 0 {
		t.Errorf("after the refill: %v %v, want admitted", w, err)
	}
}

// The failed-attempt charge goes below zero, and the wait covers the debt.
func TestValkeyUncheckedCharge(t *testing.T) {
	v, c := realStore(t)
	ctx := context.Background()
	key := freshKey(t, c)
	b := Bucket{Burst: 1, PerSecond: 1}
	if w, err := v.Take(ctx, key, b, 1, true); err != nil || w != 0 {
		t.Fatalf("first: %v %v", w, err)
	}
	if w, err := v.Take(ctx, key, b, 2, false); err != nil || w != 0 {
		t.Fatalf("unchecked: %v %v", w, err)
	}
	w, err := v.Take(ctx, key, b, 1, true)
	if err != nil || w < 2900*time.Millisecond || w > 3*time.Second {
		t.Errorf("at -2 tokens, one a second: wait %v %v, want about 3s", w, err)
	}
}

// With no refill the burst is all a client gets until the key expires.
func TestValkeyNoRefill(t *testing.T) {
	v, c := realStore(t)
	ctx := context.Background()
	key := freshKey(t, c)
	b := Bucket{Burst: 1, PerSecond: 0, IdleTTL: time.Minute}
	if w, err := v.Take(ctx, key, b, 1, true); err != nil || w != 0 {
		t.Fatalf("first: %v %v", w, err)
	}
	w, err := v.Take(ctx, key, b, 1, true)
	if err != nil || w <= 55*time.Second || w > time.Minute {
		t.Errorf("second: wait %v %v, want the key's remaining minute", w, err)
	}
}

// Many copies charging one bucket at once never admit more than it holds: the script is
// the only place a bucket is read and written.
func TestValkeyConcurrentCopiesNeverOverspend(t *testing.T) {
	_, c := realStore(t)
	ctx := context.Background()
	key := freshKey(t, c)
	b := Bucket{Burst: 20, PerSecond: 0, IdleTTL: time.Minute}
	copies := []*Valkey{NewWithClient(c), NewWithClient(c), NewWithClient(c)}
	var admitted atomic.Int64
	var wg sync.WaitGroup
	for i := range 90 {
		wg.Add(1)
		go func(s *Valkey) {
			defer wg.Done()
			if w, err := s.Take(ctx, key, b, 1, true); err == nil && w == 0 {
				admitted.Add(1)
			}
		}(copies[i%3])
	}
	wg.Wait()
	if n := admitted.Load(); n != 20 {
		t.Errorf("admitted %d across three copies, want exactly the burst of 20", n)
	}
}
