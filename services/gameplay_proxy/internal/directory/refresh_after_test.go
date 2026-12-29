package directory

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is the directory's clock in these tests. Its wait is the directory's Wait: it
// records the wait and returns without sleeping; with hold set it first reports on waiting
// and blocks until hold is closed, so a test can line several waiters up.
type fakeClock struct {
	mu      sync.Mutex
	at      time.Time
	waits   []time.Duration
	waiting chan struct{}
	hold    chan struct{}
}

func newFakeClock() *fakeClock { return &fakeClock{at: time.Now()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// wait advances the clock by d when it is not held, as a real sleep would.
func (c *fakeClock) wait(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.waits = append(c.waits, d)
	waiting, hold := c.waiting, c.hold
	c.mu.Unlock()
	if hold == nil {
		c.Advance(d)
		return nil
	}
	waiting <- struct{}{}
	select {
	case <-hold:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *fakeClock) waited() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waits...)
}

// fakeServers is an Allocator directory whose listing a test can change; it counts fetches.
type fakeServers struct {
	mu   sync.Mutex
	body string
	hits atomic.Int32
	srv  *httptest.Server
}

func newFakeServers(t *testing.T, body string) *fakeServers {
	t.Helper()
	fs := &fakeServers{body: body}
	fs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fs.hits.Add(1)
		fs.mu.Lock()
		b := fs.body
		fs.mu.Unlock()
		_, _ = w.Write([]byte(b))
	}))
	t.Cleanup(fs.srv.Close)
	return fs
}

func (fs *fakeServers) set(body string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.body = body
}

// newClockedDirectory is a relay-mode directory on c, loaded once.
func newClockedDirectory(t *testing.T, fs *fakeServers, c *fakeClock, wait func(context.Context, time.Duration) error) *Directory {
	t.Helper()
	d := New(Config{
		URL: fs.srv.URL, Key: "test-key", Refresh: time.Hour, Client: fs.srv.Client(),
		Now: c.Now, Wait: wait, Logger: testLogger(), Relay: true,
	})
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	return d
}

const (
	emptyListing = `{"servers":[]}`
	testRoomID   = "room-0123456789abcdef0123456789abcdef"
	roomListing  = `{"servers":[{"server_id":"` + testRoomID + `","internal_addr":"relay","state":"reserved",` +
		`"transport":"p2p_host","room":{"allocation_id":"a","host_player_id":"h","max_slots":1}}]}`
)

// TestRefreshAfterWaitsOutTheRateLimit is the peer-hosted race: a client's handshake
// missed the room and refreshed, the room then appeared in the Allocator, and the host's
// hello misses well inside a second later. The host's lookup must wait out the rate limit
// and fetch, not answer from the snapshot taken before the room was listed.
func TestRefreshAfterWaitsOutTheRateLimit(t *testing.T) {
	c := newFakeClock()
	fs := newFakeServers(t, emptyListing)
	d := newClockedDirectory(t, fs, c, c.wait)

	// The client's miss, outside the window: it fetches at once, and the room is not listed.
	c.Advance(2 * time.Second)
	if _, ok := d.LookupFresh(t.Context(), testRoomID, time.Second); ok {
		t.Fatal("found a room the Allocator does not list yet")
	}
	if got := fs.hits.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2 (start-up and the client's miss)", got)
	}
	if w := c.waited(); len(w) != 0 {
		t.Fatalf("waited %v outside the rate-limit window", w)
	}

	// The room is listed; the host's hello misses 400 ms after the client's refresh.
	fs.set(roomListing)
	c.Advance(400 * time.Millisecond)
	s, ok := d.LookupFresh(t.Context(), testRoomID, time.Second)
	if !ok || !s.IsRoom() {
		t.Fatalf("LookupFresh = %+v, %v; want the room from a listing fetched after the miss", s, ok)
	}
	if got := fs.hits.Load(); got != 3 {
		t.Fatalf("fetches = %d, want 3", got)
	}
	if w := c.waited(); len(w) != 1 || w[0] != 600*time.Millisecond {
		t.Fatalf("waits = %v, want one of 600ms (the rest of the window)", w)
	}

	// A miss that a completed fetch (here the poll) already postdates needs no fetch of its own.
	missedAt := c.Now()
	c.Advance(10 * time.Millisecond)
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if !d.RefreshAfter(t.Context(), missedAt, time.Second) {
		t.Fatal("RefreshAfter reported failure after a successful poll")
	}
	if got := fs.hits.Load(); got != 4 {
		t.Fatalf("fetches = %d, want 4 (the poll answered the miss)", got)
	}
}

// TestRefreshAfterSharesOneFetch: handshakes that miss together inside the window wait
// together and are answered by one fetch, so the rate limit holds for a burst.
func TestRefreshAfterSharesOneFetch(t *testing.T) {
	const n = 8
	c := newFakeClock()
	c.waiting = make(chan struct{}, n)
	c.hold = make(chan struct{})
	fs := newFakeServers(t, emptyListing)
	d := newClockedDirectory(t, fs, c, c.wait)
	fs.set(roomListing)

	missedAt := c.Now()
	results := make(chan bool, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- d.RefreshAfter(t.Context(), missedAt, time.Second)
		}()
	}
	for range n {
		<-c.waiting
	}
	c.Advance(time.Second)
	close(c.hold)
	wg.Wait()
	close(results)
	for ok := range results {
		if !ok {
			t.Fatal("a waiter reported failure")
		}
	}
	if got := fs.hits.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2 (start-up and one shared fetch)", got)
	}
	if _, ok := d.Lookup(testRoomID); !ok {
		t.Fatal("the shared fetch did not install the room")
	}
}

// TestRefreshAfterStopsWithTheContext: the wait ends with the handshake's context, and no
// fetch is made.
func TestRefreshAfterStopsWithTheContext(t *testing.T) {
	fs := newFakeServers(t, emptyListing)
	d := New(Config{URL: fs.srv.URL, Key: "test-key", Refresh: time.Hour, Client: fs.srv.Client(), Logger: testLogger()})
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if d.RefreshAfter(ctx, time.Now(), time.Hour) {
		t.Fatal("RefreshAfter succeeded with a cancelled context")
	}
	if got := fs.hits.Load(); got != 1 {
		t.Fatalf("fetches = %d, want 1", got)
	}
}

// TestRefreshAfterRateLimitsBadTickets: a srv that keeps missing (a bad ticket) waits out
// the window before each fetch, so a stream of them is at most one fetch per window, and a
// clock that does not move cannot loop the wait.
func TestRefreshAfterRateLimitsBadTickets(t *testing.T) {
	c := newFakeClock()
	fs := newFakeServers(t, emptyListing)
	d := newClockedDirectory(t, fs, c, c.wait)

	for i := range 3 {
		if _, ok := d.LookupFresh(t.Context(), "gs-nope", time.Second); ok {
			t.Fatal("found an unknown server")
		}
		if got, want := fs.hits.Load(), int32(i+2); got != want {
			t.Fatalf("miss %d: fetches = %d, want %d", i, got, want)
		}
	}
	for i, w := range c.waited() {
		if w != time.Second {
			t.Fatalf("wait %d = %v, want the full 1s window", i, w)
		}
	}

	// A clock that never moves: the call waits once, fetches once and returns.
	frozen := newFakeClock()
	d = newClockedDirectory(t, fs, frozen, func(context.Context, time.Duration) error { return nil })
	before := fs.hits.Load()
	if _, ok := d.LookupFresh(t.Context(), "gs-nope", time.Second); ok {
		t.Fatal("found an unknown server")
	}
	if got := fs.hits.Load() - before; got != 1 {
		t.Fatalf("fetches with a frozen clock = %d, want 1", got)
	}
}
