package relaybot

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// dirClock is the directory's clock in these tests. Its wait advances the clock instead of
// sleeping, so the refresh rate limit is driven without real waits.
type dirClock struct {
	mu    sync.Mutex
	at    time.Time
	waits []time.Duration
}

func (c *dirClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *dirClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func (c *dirClock) wait(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waits = append(c.waits, d)
	c.at = c.at.Add(d)
	return nil
}

func (c *dirClock) waited() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waits...)
}

// startClockedEnv starts a relay whose directory runs on a fake clock and only refreshes
// when a handshake asks (the poll is an hour), so each test controls every fetch.
func startClockedEnv(t *testing.T) (*Env, *dirClock) {
	t.Helper()
	clk := &dirClock{at: time.Now()}
	env := startEnv(t, EnvConfig{DirectoryRefresh: time.Hour, DirectoryNow: clk.Now, DirectoryWait: clk.wait})
	// The poller's first fetch (after StartEnv's own) must be done before the test moves
	// the clock, or it would land at an arbitrary point in the sequence.
	eventually(t, 2*time.Second, "the poller's first refresh", func() bool { return env.Dir.Generation() >= 2 })
	return env, clk
}

// TestHostAttachesAfterAClientMissRefreshed is the peer-hosted race seen on a staging
// deployment: the client's handshake reached the relay before the directory listed the
// room, missed it and refreshed. The room was then listed, and the host's hello missed it
// well inside a second later. The rate limit used to answer that hello from the snapshot
// taken before the room was listed, refusing the host with OTNO 4, which the host treats
// as final. It must wait out the limit, fetch, and attach.
func TestHostAttachesAfterAClientMissRefreshed(t *testing.T) {
	env, clk := startClockedEnv(t)
	rm := NewRoom(2)
	stats := &Stats{}

	// The client's miss, outside the window: it refreshes, and the room is not listed yet.
	clk.Advance(2 * time.Second)
	c, err := NewClient(env.Addr, rm, rm.ClientIDs[0], stats, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Conn.Close)
	if got := refusal(c.Join(env.Allocator.ClientClaim(rm, rm.ClientIDs[0]), 2*time.Second)); got != 4 {
		t.Fatalf("client before the room was listed: refusal %d, want 4", got)
	}

	// The room is listed; the host's hello arrives 400 ms after the client's refresh.
	env.Allocator.ListRoom(rm)
	clk.Advance(400 * time.Millisecond)
	attachHost(t, env, rm, stats, Options{})
	if got := testutil.ToFloat64(env.Metrics.HandshakeCounter("host", "unknown_server")); got != 0 {
		t.Fatalf("host unknown_server answers = %v, want 0", got)
	}
	if w := clk.waited(); len(w) != 1 || w[0] != 600*time.Millisecond {
		t.Fatalf("directory waits = %v, want one of 600ms (the rest of the rate-limit window)", w)
	}

	// The client's retry now joins the attached room.
	joinClient(t, env, rm, rm.ClientIDs[0], stats, Options{})
}

// TestClientInsideTheWindowIsTold5: a client whose handshake misses a room listed since the
// last refresh, inside the rate-limit window, is answered from a fresh listing: the room
// is known but has no host yet, so OTNO 5 (which the client retries), not OTNO 4.
func TestClientInsideTheWindowIsTold5(t *testing.T) {
	env, clk := startClockedEnv(t)
	rm := NewRoom(2)
	env.Allocator.ListRoom(rm)
	clk.Advance(300 * time.Millisecond)
	stats := &Stats{}

	c, err := NewClient(env.Addr, rm, rm.ClientIDs[0], stats, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Conn.Close)
	claim := env.Allocator.ClientClaim(rm, rm.ClientIDs[0])
	errc := make(chan error, 1)
	go func() { errc <- c.Join(claim, 10*time.Second) }()
	eventually(t, 3*time.Second, "an OTNO 5", func() bool {
		return testutil.ToFloat64(env.Metrics.HandshakeCounter("client", "host_not_ready")) >= 1
	})
	if got := testutil.ToFloat64(env.Metrics.HandshakeCounter("client", "unknown_server")); got != 0 {
		t.Fatalf("client unknown_server answers = %v, want 0", got)
	}
	attachHost(t, env, rm, stats, Options{})
	if err := <-errc; err != nil {
		t.Fatalf("client join after the host arrived: %v", err)
	}
}
