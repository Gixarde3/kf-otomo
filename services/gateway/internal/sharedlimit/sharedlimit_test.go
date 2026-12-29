package sharedlimit

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeStore is an in-memory Store with the script's semantics, one clock, and a switch
// that makes it fail, so the tests can stand in for Valkey and for its outage.
type fakeStore struct {
	mu      sync.Mutex
	now     time.Time
	buckets map[string]*fakeBucket
	fail    error
	block   bool // wait for the context instead of answering
	calls   int
	keys    []string
}

type fakeBucket struct {
	tok float64
	at  time.Time
}

func newFake() *fakeStore {
	return &fakeStore{now: time.Unix(1_800_000_000, 0), buckets: map[string]*fakeBucket{}}
}

func (f *fakeStore) Take(ctx context.Context, key string, b Bucket, cost float64, check bool) (time.Duration, error) {
	f.mu.Lock()
	f.calls++
	f.keys = append(f.keys, key)
	block, fail := f.block, f.fail
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	if fail != nil {
		return 0, fail
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	bk := f.buckets[key]
	if bk == nil {
		bk = &fakeBucket{tok: b.Burst, at: f.now}
		f.buckets[key] = bk
	}
	if el := f.now.Sub(bk.at).Seconds(); el > 0 {
		bk.tok = min(b.Burst, bk.tok+el*b.PerSecond)
	}
	bk.at = f.now
	if check && bk.tok < cost {
		if b.PerSecond <= 0 {
			return b.IdleTTL, nil
		}
		return max(time.Millisecond, time.Duration((cost-bk.tok)/b.PerSecond*float64(time.Second))), nil
	}
	bk.tok -= cost
	return 0, nil
}

func (f *fakeStore) set(fn func(f *fakeStore)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

var bucket = Bucket{Burst: 3, PerSecond: 1, IdleTTL: time.Minute}

// Two copies of a service over one store share one bucket per client: what one copy
// spends, the other cannot. This is the whole point of the package.
func TestCopiesShareABucket(t *testing.T) {
	store := newFake()
	a := New(store, "rl:test:general:", Options{})
	b := New(store, "rl:test:general:", Options{})
	ctx := context.Background()

	for i, s := range []*Shared{a, b, a} {
		if wait, ok := s.Take(ctx, "10.0.0.1", bucket, 1, true); !ok || wait != 0 {
			t.Fatalf("request %d: wait %v answered %v, want admitted", i, wait, ok)
		}
	}
	wait, ok := b.Take(ctx, "10.0.0.1", bucket, 1, true)
	if !ok || wait <= 0 {
		t.Fatalf("a fourth request on either copy: wait %v answered %v, want refused", wait, ok)
	}
	if wait != time.Second {
		t.Errorf("wait = %v, want 1s (one token at one a second)", wait)
	}
	if wait, ok := a.Take(ctx, "10.0.0.2", bucket, 1, true); !ok || wait != 0 {
		t.Errorf("another client: wait %v answered %v, want admitted", wait, ok)
	}
	store.set(func(f *fakeStore) { f.now = f.now.Add(time.Second) })
	if wait, ok := b.Take(ctx, "10.0.0.1", bucket, 1, true); !ok || wait != 0 {
		t.Errorf("after a second's refill: wait %v answered %v, want admitted", wait, ok)
	}
}

// The prefix names the route class, so the same client has separate buckets per class.
func TestThePrefixSeparatesRouteClasses(t *testing.T) {
	store := newFake()
	login := New(store, "rl:test:login:", Options{})
	general := New(store, "rl:test:general:", Options{})
	one := Bucket{Burst: 1, PerSecond: 0, IdleTTL: time.Minute}
	ctx := context.Background()
	if w, _ := login.Take(ctx, "c", one, 1, true); w != 0 {
		t.Fatal("first login refused")
	}
	if w, _ := general.Take(ctx, "c", one, 1, true); w != 0 {
		t.Error("the general class was charged by a login")
	}
	if store.keys[0] != "rl:test:login:c" || store.keys[1] != "rl:test:general:c" {
		t.Errorf("keys = %q", store.keys)
	}
}

// An unchecked charge (a failed attempt's extra cost) always lands, and can take the
// bucket below zero, so the next check waits for the debt to refill too.
func TestAnUncheckedChargeCanGoBelowZero(t *testing.T) {
	store := newFake()
	s := New(store, "p:", Options{})
	ctx := context.Background()
	b := Bucket{Burst: 2, PerSecond: 1}
	s.Take(ctx, "c", b, 1, true)
	if w, ok := s.Take(ctx, "c", b, 2, false); !ok || w != 0 {
		t.Fatalf("unchecked charge: %v %v", w, ok)
	}
	w, ok := s.Take(ctx, "c", b, 1, true)
	if !ok || w != 2*time.Second {
		t.Errorf("after going to -1: wait %v, want 2s", w)
	}
}

// A store failure is never an admission: Take says it did not answer, the caller asks its
// local limiter, and the store is left alone for the cooldown. OnChange hears the switch
// once each way.
func TestAFailureFallsBackAndCoolsDown(t *testing.T) {
	store := newFake()
	now := time.Unix(1_800_000_000, 0)
	var changes []bool
	s := New(store, "p:", Options{Cooldown: 2 * time.Second, Now: func() time.Time { return now },
		OnChange: func(degraded bool, err error) {
			if degraded && err == nil {
				t.Error("a switch to the local limiter without its cause")
			}
			changes = append(changes, degraded)
		}})
	ctx := context.Background()

	store.set(func(f *fakeStore) { f.fail = errors.New("connection refused") })
	if _, ok := s.Take(ctx, "c", bucket, 1, true); ok {
		t.Fatal("a failed store answered")
	}
	if !s.Degraded() {
		t.Error("not degraded after a failure")
	}
	for range 5 {
		if _, ok := s.Take(ctx, "c", bucket, 1, true); ok {
			t.Fatal("answered during the cooldown")
		}
	}
	if store.calls != 1 {
		t.Errorf("store called %d times in the cooldown, want 1", store.calls)
	}

	store.set(func(f *fakeStore) { f.fail = nil })
	now = now.Add(2 * time.Second)
	if w, ok := s.Take(ctx, "c", bucket, 1, true); !ok || w != 0 {
		t.Errorf("after the cooldown: %v %v, want admitted by the store", w, ok)
	}
	if s.Degraded() {
		t.Error("still degraded after the store answered")
	}
	if len(changes) != 2 || !changes[0] || changes[1] {
		t.Errorf("changes = %v, want [true false]", changes)
	}
}

// A store that hangs is cut off by the timeout and treated as down.
func TestASlowStoreTimesOut(t *testing.T) {
	store := newFake()
	store.block = true
	s := New(store, "p:", Options{Timeout: 20 * time.Millisecond})
	start := time.Now()
	if _, ok := s.Take(context.Background(), "c", bucket, 1, true); ok {
		t.Fatal("a hung store answered")
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("took %v, want about the 20ms timeout", el)
	}
	if !s.Degraded() {
		t.Error("a timeout did not count as a failure")
	}
}

// A request that went away (the client hung up) is not evidence against the store.
func TestACancelledRequestDoesNotTripTheCooldown(t *testing.T) {
	store := newFake()
	store.block = true
	s := New(store, "p:", Options{Timeout: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := s.Take(ctx, "c", bucket, 1, true); ok {
		t.Fatal("answered for a cancelled request")
	}
	if s.Degraded() {
		t.Error("a cancelled request put the limiter in fallback")
	}
}

// Before its first connection the Valkey store refuses to answer rather than admit, and
// Connect itself never blocks on an unreachable server.
func TestValkeyBeforeConnectingIsNotAnAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	v, err := Connect(ctx, "valkey://127.0.0.1:1/0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if el := time.Since(start); el > time.Second {
		t.Errorf("Connect blocked for %v", el)
	}
	if _, err := v.Take(ctx, "k", bucket, 1, true); !errors.Is(err, ErrNotConnected) {
		t.Errorf("Take before connecting: %v, want ErrNotConnected", err)
	}
	s := New(v, "p:", Options{})
	if _, ok := s.Take(ctx, "c", bucket, 1, true); ok {
		t.Error("Shared answered with no connection")
	}
}

func TestParseURL(t *testing.T) {
	if err := ParseURL("X_VALKEY_URL", "valkey://default:pw@valkey:6379/5"); err != nil {
		t.Errorf("a good URL: %v", err)
	}
	if err := ParseURL("X_VALKEY_URL", "http://valkey"); err == nil {
		t.Error("a bad scheme was accepted")
	}
}

// TestClientOptionsSentinel: a URL naming a master set connects through the Sentinels at its
// addresses, with the URL's credentials for the Sentinels too; a plain URL is one server.
func TestClientOptionsSentinel(t *testing.T) {
	opt, err := ClientOptions("valkey://default:pw@sentinel-a:26379/0?master_set=otomo&addr=sentinel-b:26379&addr=sentinel-c:26379")
	if err != nil {
		t.Fatalf("ClientOptions: %v", err)
	}
	if opt.Sentinel.MasterSet != "otomo" {
		t.Errorf("master set = %q, want otomo", opt.Sentinel.MasterSet)
	}
	if len(opt.InitAddress) != 3 || opt.InitAddress[0] != "sentinel-a:26379" || opt.InitAddress[2] != "sentinel-c:26379" {
		t.Errorf("sentinel addresses = %v", opt.InitAddress)
	}
	if opt.Sentinel.Username != "default" || opt.Sentinel.Password != "pw" || opt.Password != "pw" {
		t.Errorf("credentials: sentinel %q/%q, server %q", opt.Sentinel.Username, opt.Sentinel.Password, opt.Password)
	}

	plain, err := ClientOptions("valkey://default:pw@valkey:6379/0")
	if err != nil {
		t.Fatalf("ClientOptions: %v", err)
	}
	if plain.Sentinel.MasterSet != "" || plain.Sentinel.Password != "" || len(plain.InitAddress) != 1 {
		t.Errorf("a plain URL became a sentinel one: %+v", plain.Sentinel)
	}
}
