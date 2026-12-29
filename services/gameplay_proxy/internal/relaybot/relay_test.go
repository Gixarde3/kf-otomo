package relaybot

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/proxy"
)

func startEnv(t *testing.T, cfg EnvConfig) *Env {
	t.Helper()
	env, err := StartEnv(cfg)
	if err != nil {
		t.Fatalf("StartEnv: %v", err)
	}
	t.Cleanup(env.Close)
	return env
}

// room adds a room and makes the proxy's directory know it.
func room(t *testing.T, env *Env, players int) Room {
	t.Helper()
	rm := env.Allocator.AddRoom(players)
	env.RefreshDirectory()
	return rm
}

func attachHost(t *testing.T, env *Env, rm Room, stats *Stats, o Options) *Host {
	t.Helper()
	h, err := NewHost(env.Addr, rm, stats, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Conn.Close)
	if err := h.Attach(env.Allocator.HostClaim(rm, h.PublicKey()), 5*time.Second); err != nil {
		t.Fatalf("host attach: %v", err)
	}
	return h
}

func joinClient(t *testing.T, env *Env, rm Room, player string, stats *Stats, o Options) *Client {
	t.Helper()
	c, err := NewClient(env.Addr, rm, player, stats, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Conn.Close)
	if err := c.Join(env.Allocator.ClientClaim(rm, player), 5*time.Second); err != nil {
		t.Fatalf("client join: %v", err)
	}
	return c
}

func refusal(err error) byte {
	var r *ErrRefused
	if errors.As(err, &r) {
		return r.Reason
	}
	return 0
}

func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// play runs a room's host and clients for d with measurement on.
func play(ctx context.Context, h *Host, clients []*Client) {
	go h.Run(ctx)
	for _, c := range clients {
		go c.Run(ctx)
	}
}

func TestRelayEndToEnd(t *testing.T) {
	env := startEnv(t, EnvConfig{})
	rm := room(t, env, 4)
	stats := &Stats{}
	h := attachHost(t, env, rm, stats, Options{})
	var clients []*Client
	for _, id := range rm.ClientIDs {
		clients = append(clients, joinClient(t, env, rm, id, stats, Options{}))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	play(ctx, h, clients)
	eventually(t, 2*time.Second, "three JOINs", func() bool { live, _ := h.Joined(); return live == 3 })
	time.Sleep(200 * time.Millisecond)
	stats.Measure(true)
	time.Sleep(1500 * time.Millisecond)
	stats.Measure(false)
	time.Sleep(200 * time.Millisecond)

	if stats.Leaks.Load() != 0 || stats.Malformed.Load() != 0 {
		t.Fatalf("leaks %d malformed %d", stats.Leaks.Load(), stats.Malformed.Load())
	}
	if s, r := stats.SentToHost.Load(), stats.RecvByHost.Load(); s == 0 || r < s*95/100 {
		t.Fatalf("to host: sent %d received %d", s, r)
	}
	if s, r := stats.SentToClient.Load(), stats.RecvByClient.Load(); s == 0 || r < s*95/100 {
		t.Fatalf("to clients: sent %d received %d", s, r)
	}
	p50, p99, _ := stats.Percentiles(true)
	t.Logf("to host p50 %v p99 %v", p50, p99)
	eventually(t, 3*time.Second, "host_ready and joined events", func() bool {
		return env.Allocator.HasEvent("host_ready") && env.Allocator.HasEvent("joined")
	})
	eventually(t, 3*time.Second, "a heartbeat listing the room with 4 players", func() bool {
		_, hb := env.Allocator.Heartbeats()
		rooms, _ := hb["rooms"].([]any)
		if len(rooms) != 1 {
			return false
		}
		r := rooms[0].(map[string]any)
		return r["players_connected"] == float64(4) && r["host_attached"] == true
	})

	// END(ok) closes the room as "ended" and is acknowledged.
	if !h.End(proxy.EndOK) {
		t.Fatal("END was not acknowledged")
	}
	eventually(t, 3*time.Second, "ended report", func() bool {
		e := env.Allocator.Ended()
		return len(e) == 1 && e[0].Reason == "ended" && e[0].RoomID == rm.ID
	})
}

func TestClientBeforeHostIsTold5AndRetries(t *testing.T) {
	env := startEnv(t, EnvConfig{})
	rm := room(t, env, 2)
	stats := &Stats{}
	c, err := NewClient(env.Addr, rm, rm.ClientIDs[0], stats, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Conn.Close()
	claim := env.Allocator.ClientClaim(rm, rm.ClientIDs[0])
	errc := make(chan error, 1)
	go func() { errc <- c.Join(claim, 10*time.Second) }()
	time.Sleep(1200 * time.Millisecond) // at least two OTNO 5 answers
	if got := testutil.ToFloat64(env.Metrics.HandshakeCounter("client", "host_not_ready")); got < 2 {
		t.Fatalf("host_not_ready answers = %v, want ≥ 2", got)
	}
	attachHost(t, env, rm, stats, Options{})
	if err := <-errc; err != nil {
		t.Fatalf("client join after the host arrived: %v (the same claim must still work)", err)
	}
}

func TestHostHandshakeRefusals(t *testing.T) {
	env := startEnv(t, EnvConfig{Relay: proxy.RelayConfig{Region: "sg"}})
	env.Allocator.Region = "sg"
	rm := room(t, env, 3)
	fa := env.Allocator
	otherPub, otherPriv, _ := ed25519.GenerateKey(rand.Reader)

	cases := []struct {
		name  string
		claim func(pub ed25519.PublicKey) string
		want  byte
	}{
		{"client claim on OTH1", func(ed25519.PublicKey) string { return fa.ClientClaim(rm, rm.HostID) }, 1},
		{"key the claim does not name", func(ed25519.PublicKey) string { return fa.HostClaim(rm, otherPub) }, 1},
		{"host claim for a non-host player", func(pub ed25519.PublicKey) string {
			return fa.Mint(ClaimOptions{Subject: rm.ClientIDs[0], Alloc: rm.AllocationID, Srv: rm.ID, HostKey: pub, Region: "sg"})
		}, 1},
		{"another allocation's claim", func(pub ed25519.PublicKey) string {
			return fa.Mint(ClaimOptions{Subject: rm.HostID, Alloc: NewID(), Srv: rm.ID, HostKey: pub, Region: "sg"})
		}, 1},
		{"another region", func(pub ed25519.PublicKey) string {
			return fa.Mint(ClaimOptions{Subject: rm.HostID, Alloc: rm.AllocationID, Srv: rm.ID, HostKey: pub, Region: "eu"})
		}, 1},
		{"role host without cnf", func(ed25519.PublicKey) string {
			return fa.Mint(ClaimOptions{Subject: rm.HostID, Alloc: rm.AllocationID, Srv: rm.ID, Role: "host", Region: "sg"})
		}, 1},
		{"expired", func(pub ed25519.PublicKey) string {
			return fa.Mint(ClaimOptions{Subject: rm.HostID, Alloc: rm.AllocationID, Srv: rm.ID, HostKey: pub, Region: "sg", TTL: -time.Minute})
		}, 2},
		{"unknown room", func(pub ed25519.PublicKey) string {
			return fa.Mint(ClaimOptions{Subject: rm.HostID, Alloc: rm.AllocationID, Srv: "room-ffffffffffffffffffffffffffffffff", HostKey: pub, Region: "sg"})
		}, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := NewHost(env.Addr, rm, &Stats{}, Options{})
			defer h.Conn.Close()
			if got := refusal(h.Attach(tc.claim(h.PublicKey()), 2*time.Second)); got != tc.want {
				t.Fatalf("refusal = %d, want %d", got, tc.want)
			}
		})
	}

	// A proof signed with a key other than the one in OTH1 is refused, and nothing attaches.
	t.Run("forged proof", func(t *testing.T) {
		h, _ := NewHost(env.Addr, rm, &Stats{}, Options{})
		defer h.Conn.Close()
		claim := fa.HostClaim(rm, h.PublicKey())
		h.priv = otherPriv // signs with the wrong key, presents the right one
		if got := refusal(h.Attach(claim, 2*time.Second)); got != 1 {
			t.Fatalf("refusal = %d, want 1", got)
		}
		if got := testutil.ToFloat64(env.Metrics.HandshakeCounter("host", "bad_proof")); got != 1 {
			t.Fatalf("bad_proof = %v", got)
		}
	})
}

func TestReplayAndHijack(t *testing.T) {
	env := startEnv(t, EnvConfig{})
	rm := room(t, env, 3)
	fa := env.Allocator
	stats := &Stats{}
	h, _ := NewHost(env.Addr, rm, stats, Options{})
	defer h.Conn.Close()
	claim := fa.HostClaim(rm, h.PublicKey())
	if err := h.Attach(claim, 3*time.Second); err != nil {
		t.Fatal(err)
	}

	// The same host claim from another socket (a copied claim, even with the key) is reused.
	h2, _ := NewHost(env.Addr, rm, stats, Options{})
	defer h2.Conn.Close()
	h2.pub, h2.priv = h.pub, h.priv
	if got := refusal(h2.Attach(claim, 2*time.Second)); got != 3 {
		t.Fatalf("replayed host claim: refusal %d, want 3", got)
	}

	// A second host with its own key and a valid host claim cannot take the room.
	h3, _ := NewHost(env.Addr, rm, stats, Options{})
	defer h3.Conn.Close()
	if got := refusal(h3.Attach(fa.HostClaim(rm, h3.PublicKey()), 2*time.Second)); got != 6 {
		t.Fatalf("hijack: refusal %d, want 6", got)
	}

	// A client claim replayed from a second address is reused; from its own address it is OTOK.
	c := joinClient(t, env, rm, rm.ClientIDs[0], stats, Options{})
	cclaim := fa.ClientClaim(rm, rm.ClientIDs[1])
	c2, _ := NewClient(env.Addr, rm, rm.ClientIDs[1], stats, Options{})
	defer c2.Conn.Close()
	if err := c2.Join(cclaim, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	c3, _ := NewClient(env.Addr, rm, rm.ClientIDs[1], stats, Options{})
	defer c3.Conn.Close()
	if got := refusal(c3.Join(cclaim, 2*time.Second)); got != 3 {
		t.Fatalf("replayed client claim: refusal %d, want 3", got)
	}
	_ = c

	// The room's host cannot join its own room as a client.
	c4, _ := NewClient(env.Addr, rm, rm.HostID, stats, Options{})
	defer c4.Conn.Close()
	if got := refusal(c4.Join(fa.ClientClaim(rm, rm.HostID), 2*time.Second)); got != 1 {
		t.Fatalf("host as client: refusal %d, want 1", got)
	}

	// A third player with a valid claim for a full room (2 slots, both taken) is OTNO 6.
	c5, _ := NewClient(env.Addr, rm, NewID(), stats, Options{})
	defer c5.Conn.Close()
	if got := refusal(c5.Join(fa.ClientClaim(rm, c5.PlayerID), 2*time.Second)); got != 6 {
		t.Fatalf("slot overflow: refusal %d, want 6", got)
	}

	// Host frames with a wrong token, from the host's own address, are dropped and counted.
	h.SendRawFrame(proxy.FrameData, 1, h.Token()^1, []byte("forged"))
	h.SendRawFrame(proxy.FrameEnd, 0, h.Token()+1, []byte{0})
	eventually(t, time.Second, "bad_token drops", func() bool {
		return testutil.ToFloat64(env.Metrics.DroppedCounter("bad_token")) == 2
	})
	if env.Proxy.Relay().RoomCount() != 1 {
		t.Fatal("a forged END closed the room")
	}

	// A stranger sending host frames from an unknown address gets no answer and changes nothing.
	stranger, _ := Dial(env.Addr, Impair{})
	defer stranger.Close()
	stranger.SendRaw(proxy.EncodeHostFrame(nil, proxy.FrameEnd, 0, h.Token(), []byte{0}))
	buf := make([]byte, 64)
	if _, err := stranger.Recv(buf, 300*time.Millisecond); err == nil {
		t.Fatal("the proxy answered a stranger's host frame")
	}
	if env.Proxy.Relay().RoomCount() != 1 {
		t.Fatal("a stranger's END closed the room")
	}
}

func TestBudgetsDropAFlood(t *testing.T) {
	env := startEnv(t, EnvConfig{})
	rm := room(t, env, 2)
	stats := &Stats{}
	h := attachHost(t, env, rm, stats, Options{})
	c := joinClient(t, env, rm, rm.ClientIDs[0], stats, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx)
	eventually(t, 2*time.Second, "join", func() bool { live, _ := h.Joined(); return live == 1 })

	// 2,000 datagrams far faster than the 120 pps bucket (burst 240) refills: it must drop most.
	// The flood is paced in bursts of 100 with a 1 ms gap: sent back to back, a loaded runner (and
	// the race detector in CI) overflows the loopback socket buffer, so the kernel drops datagrams
	// before the proxy ever counts them and the exact count is not the proxy's to promise. Even
	// paced, 2,000 datagrams arrive in about 20 ms, roughly 100x the budget's rate.
	pl := encodePayload(nil, RoomTag(rm.ID), kindInput, 1, uuidBytes(c.PlayerID), 200)
	for i := 0; i < 2000; i++ {
		c.SendRaw(pl)
		if i%100 == 99 {
			time.Sleep(time.Millisecond)
		}
	}
	// And oversize datagrams: UDP may lose one, so send a few and require at least one counted.
	for i := 0; i < 3; i++ {
		c.SendRaw(make([]byte, 1401))
		time.Sleep(time.Millisecond)
	}
	// What the budget guarantees is that a flood is mostly dropped, not an exact tally: a floor of
	// 1,000 of 2,000 still proves it (a broken budget admits all of them), with real time to arrive.
	eventually(t, 15*time.Second, "budget drops", func() bool {
		return testutil.ToFloat64(env.Metrics.DroppedCounter("client_budget")) >= 1000 &&
			testutil.ToFloat64(env.Metrics.DroppedCounter("oversize")) >= 1
	})
	if got := testutil.ToFloat64(env.Metrics.DroppedCounter("client_budget")); got > 1800 {
		t.Logf("client_budget drops %v (burst admitted %v)", got, 2000-got)
	}
}

func TestHostLostAfterGrace(t *testing.T) {
	env := startEnv(t, EnvConfig{Relay: proxy.RelayConfig{HostIdle: 400 * time.Millisecond, Grace: 800 * time.Millisecond}})
	rm := room(t, env, 2)
	stats := &Stats{}
	h := attachHost(t, env, rm, stats, Options{})
	c := joinClient(t, env, rm, rm.ClientIDs[0], stats, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	play(ctx, h, []*Client{c})
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	h.Conn.SetBlackout(true)
	eventually(t, 5*time.Second, "host_lost end report", func() bool {
		e := env.Allocator.Ended()
		return len(e) == 1 && e[0].Reason == "host_lost"
	})
	took := time.Since(start)
	if took < 1100*time.Millisecond {
		t.Fatalf("host_lost after %v, before idle+grace", took)
	}
	eventually(t, 3*time.Second, "host_lost event", func() bool { return env.Allocator.HasEvent("host_lost") })
	// A late host claim for the closed room is refused, not reopened.
	h2, _ := NewHost(env.Addr, rm, stats, Options{})
	defer h2.Conn.Close()
	if got := refusal(h2.Attach(env.Allocator.HostClaim(rm, h2.PublicKey()), 2*time.Second)); got != 6 && got != 4 {
		t.Fatalf("late host after host_lost: refusal %d, want 6 or 4", got)
	}
}

func TestHostResumesInsideGrace(t *testing.T) {
	env := startEnv(t, EnvConfig{Relay: proxy.RelayConfig{HostIdle: 400 * time.Millisecond, Grace: 5 * time.Second}})
	rm := room(t, env, 3)
	stats := &Stats{}
	h := attachHost(t, env, rm, stats, Options{})
	var clients []*Client
	for _, id := range rm.ClientIDs {
		clients = append(clients, joinClient(t, env, rm, id, stats, Options{}))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	play(ctx, h, clients)
	eventually(t, 2*time.Second, "joins", func() bool { live, _ := h.Joined(); return live == 2 })

	// Blackout long enough for grace, then come back from a new port with a fresh claim.
	h.Conn.SetBlackout(true)
	eventually(t, 3*time.Second, "grace (host_lost event)", func() bool { return env.Allocator.HasEvent("host_lost") })
	if err := h.Conn.Rebind(); err != nil {
		t.Fatal(err)
	}
	h.Conn.SetBlackout(false)
	if err := h.Attach(env.Allocator.HostClaim(rm, h.PublicKey()), 3*time.Second); err != nil {
		t.Fatalf("resume: %v", err)
	}
	eventually(t, 2*time.Second, "JOIN re-sent for both slots", func() bool { _, total := h.Joined(); return total >= 4 })
	eventually(t, 3*time.Second, "host_resumed event", func() bool { return env.Allocator.HasEvent("host_resumed") })
	// Traffic flows again in both directions.
	before := clients[0].Received()
	eventually(t, 2*time.Second, "snapshots after resume", func() bool { return clients[0].Received() > before+5 })
	if len(env.Allocator.Ended()) != 0 {
		t.Fatalf("a resumed room was ended: %v", env.Allocator.Ended())
	}
	// A different key still cannot resume it.
	h2, _ := NewHost(env.Addr, rm, stats, Options{})
	defer h2.Conn.Close()
	if got := refusal(h2.Attach(env.Allocator.HostClaim(rm, h2.PublicKey()), 2*time.Second)); got != 6 {
		t.Fatalf("resume with another key: refusal %d, want 6", got)
	}
}

func TestKickAndIdleSendLeave(t *testing.T) {
	env := startEnv(t, EnvConfig{Relay: proxy.RelayConfig{ClientIdle: 600 * time.Millisecond}})
	rm := room(t, env, 3)
	stats := &Stats{}
	h := attachHost(t, env, rm, stats, Options{})
	c1 := joinClient(t, env, rm, rm.ClientIDs[0], stats, Options{})
	_ = joinClient(t, env, rm, rm.ClientIDs[1], stats, Options{}) // sends nothing: idles out
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	play(ctx, h, []*Client{c1})
	eventually(t, 2*time.Second, "joins", func() bool { _, total := h.Joined(); return total == 2 })
	eventually(t, 3*time.Second, "idle LEAVE", func() bool { l := h.Leaves(); return len(l) == 1 && l[0] == proxy.LeaveIdle })
	h.Kick(1)
	eventually(t, 2*time.Second, "kick LEAVE", func() bool { l := h.Leaves(); return len(l) == 2 && l[1] == proxy.LeaveKicked })
	eventually(t, 3*time.Second, "left events with byte counts", func() bool { return env.Allocator.HasEvent("left") })
}

func TestRoomEndedByTheAllocatorCloses(t *testing.T) {
	env := startEnv(t, EnvConfig{})
	rm := room(t, env, 2)
	attachHost(t, env, rm, &Stats{}, Options{})
	env.Allocator.EndRoom(rm.ID)
	eventually(t, 5*time.Second, "room closed", func() bool { return env.Proxy.Relay().RoomCount() == 0 })
}

func TestProbe(t *testing.T) {
	env := startEnv(t, EnvConfig{})
	c, _ := Dial(env.Addr, Impair{})
	defer c.Close()
	var nonce [proxy.ProbeNonceLen]byte
	copy(nonce[:], "abcdefgh")
	buf := make([]byte, 128)

	c.SendRaw(proxy.EncodeProbe(nonce))
	n, err := c.Recv(buf, time.Second)
	if err != nil {
		t.Fatalf("no OTP2: %v", err)
	}
	if got, ok := proxy.DecodeProbeEcho(buf[:n]); !ok || got != nonce || n > proxy.ProbeLen {
		t.Fatalf("echo = %q", buf[:n])
	}
	// A short probe is not answered.
	c.SendRaw(proxy.EncodeProbe(nonce)[:63])
	if _, err := c.Recv(buf, 300*time.Millisecond); err == nil {
		t.Fatal("a 63-byte probe was answered")
	}
	// At most 20 per second per source.
	answered := 0
	for i := 0; i < 60; i++ {
		c.SendRaw(proxy.EncodeProbe(nonce))
	}
	for {
		if _, err := c.Recv(buf, 300*time.Millisecond); err != nil {
			break
		}
		answered++
	}
	// The bucket holds one second (20) and refills at 20/s while the earlier probes and the
	// reads take their few hundred milliseconds, so a little over 20 is the right answer.
	if answered > 30 {
		t.Fatalf("answered %d of 60 probes in a burst, want about 20", answered)
	}
}

// TestManyRoomsNoCrossTalk runs 25 rooms of 4 at once briefly and requires zero leaks.
func TestManyRoomsNoCrossTalk(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	env := startEnv(t, EnvConfig{})
	stats := &Stats{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var hosts []*Host
	for i := 0; i < 25; i++ {
		rm := env.Allocator.AddRoom(4)
		wg.Add(1)
		go func() {
			defer wg.Done()
			env.RefreshDirectory()
			h, err := NewHost(env.Addr, rm, stats, Options{})
			if err != nil {
				t.Error(err)
				return
			}
			t.Cleanup(h.Conn.Close)
			if err := h.Attach(env.Allocator.HostClaim(rm, h.PublicKey()), 5*time.Second); err != nil {
				t.Error(err)
				return
			}
			var cs []*Client
			for _, id := range rm.ClientIDs {
				c, _ := NewClient(env.Addr, rm, id, stats, Options{})
				t.Cleanup(c.Conn.Close)
				if err := c.Join(env.Allocator.ClientClaim(rm, id), 5*time.Second); err != nil {
					t.Error(err)
					return
				}
				cs = append(cs, c)
			}
			play(ctx, h, cs)
			mu.Lock()
			hosts = append(hosts, h)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	time.Sleep(300 * time.Millisecond)
	stats.Measure(true)
	time.Sleep(2 * time.Second)
	stats.Measure(false)
	time.Sleep(200 * time.Millisecond)
	if stats.Leaks.Load() != 0 {
		t.Fatalf("%d datagrams crossed rooms or slots", stats.Leaks.Load())
	}
	if s, r := stats.SentToHost.Load(), stats.RecvByHost.Load(); r < s*95/100 {
		t.Fatalf("to host: sent %d received %d", s, r)
	}
	p50, p99, n := stats.Percentiles(false)
	t.Logf("25x4: to-client one-way p50 %v p99 %v over %d samples", p50, p99, n)
	if env.Proxy.Relay().RoomCount() != 25 {
		t.Fatalf("rooms = %d", env.Proxy.Relay().RoomCount())
	}
	// A 26th room is refused by the cap.
	rm := room(t, env, 2)
	h, _ := NewHost(env.Addr, rm, stats, Options{})
	defer h.Conn.Close()
	if got := refusal(h.Attach(env.Allocator.HostClaim(rm, h.PublicKey()), 2*time.Second)); got != 6 {
		t.Fatalf("26th room: refusal %d, want 6", got)
	}
}

func TestImpairedProfile(t *testing.T) {
	env := startEnv(t, EnvConfig{})
	rm := room(t, env, 2)
	stats := &Stats{}
	o := Options{Impair: Impair{Loss: 0.02, Delay: 40 * time.Millisecond}}
	h := attachHost(t, env, rm, stats, o)
	c := joinClient(t, env, rm, rm.ClientIDs[0], stats, o)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	play(ctx, h, []*Client{c})
	time.Sleep(300 * time.Millisecond)
	stats.Measure(true)
	time.Sleep(1500 * time.Millisecond)
	stats.Measure(false)
	time.Sleep(300 * time.Millisecond)
	p50, _, _ := stats.Percentiles(false)
	if p50 < 40*time.Millisecond || p50 > 80*time.Millisecond {
		t.Fatalf("p50 under 40 ms delay = %v", p50)
	}
}

// TestRelayModeKeepsTheDedicatedRefusals: on a relay-mode proxy, an OTJ1 for a server
// the directory does not hold still gets the dedicated path's OTNO 4 (the dedicated
// forwarding itself is covered by the proxy package's own end-to-end tests).
func TestRelayModeKeepsTheDedicatedRefusals(t *testing.T) {
	env := startEnv(t, EnvConfig{})
	c, _ := Dial(env.Addr, Impair{})
	defer c.Close()
	hs, _ := proxy.EncodeHandshake(env.Allocator.Mint(ClaimOptions{Subject: NewID(), Alloc: NewID(), Srv: "gs-1"}))
	c.SendRaw(hs)
	buf := make([]byte, 16)
	n, err := c.Recv(buf, 2*time.Second)
	if err != nil || string(buf[:n]) != "OTNO\x04" {
		t.Fatalf("answer = %q %v, want OTNO 4", buf[:n], err)
	}
}

// TestARoomLivesOnTheProxyItsClaimsName: a registered relay attaches a host and admits a
// client whose claims name it, and refuses both when the claims name another proxy, so a
// room cannot be split across two relays (design/39 §3.5).
func TestARoomLivesOnTheProxyItsClaimsName(t *testing.T) {
	env := startEnv(t, EnvConfig{ProxyID: "proxy-a"})
	rm := room(t, env, 2)
	fa := env.Allocator

	elsewhere, _ := NewHost(env.Addr, rm, &Stats{}, Options{})
	defer elsewhere.Conn.Close()
	claim := fa.Mint(ClaimOptions{Subject: rm.HostID, Alloc: rm.AllocationID, Srv: rm.ID,
		HostKey: elsewhere.PublicKey(), Proxy: "proxy-b"})
	if got := refusal(elsewhere.Attach(claim, 2*time.Second)); got != 1 {
		t.Fatalf("a host claim for proxy-b at proxy-a: refusal = %d, want 1", got)
	}

	attachHost(t, env, rm, &Stats{}, Options{})
	c, err := NewClient(env.Addr, rm, rm.ClientIDs[0], &Stats{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Conn.Close()
	other := fa.Mint(ClaimOptions{Subject: rm.ClientIDs[0], Alloc: rm.AllocationID, Srv: rm.ID, Proxy: "proxy-b"})
	if got := refusal(c.Join(other, 2*time.Second)); got != 1 {
		t.Fatalf("a client claim for proxy-b at proxy-a: refusal = %d, want 1", got)
	}
	joinClient(t, env, rm, rm.ClientIDs[0], &Stats{}, Options{})
}
