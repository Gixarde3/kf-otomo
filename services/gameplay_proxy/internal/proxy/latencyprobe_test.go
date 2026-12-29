package proxy

import (
	"bytes"
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/directory"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
)

func TestLatencyWireRoundTrip(t *testing.T) {
	nonce := [LatencyNonceLen]byte{1, 2, 3, 4, 5, 6, 7, 8}
	probe := EncodeLatencyProbe(nonce)
	if len(probe) != LatencyProbeLen || !IsLatencyProbe(probe) {
		t.Fatalf("probe is %d bytes, IsLatencyProbe %v", len(probe), IsLatencyProbe(probe))
	}
	for _, bad := range [][]byte{probe[:LatencyProbeLen-1], append(append([]byte{}, probe...), 0), []byte("OTJ1")} {
		if IsLatencyProbe(bad) {
			t.Fatalf("a %d-byte datagram passed as a probe", len(bad))
		}
	}

	lp := newLatencyProber(LatencyProbeConfig{Region: "eu-west", ProxyID: "proxy-a", PerIP: 5, Total: 100}, nil, time.Now())
	out, isProbe := lp.answer(netip.MustParseAddrPort("192.0.2.1:5000"), probe, time.Now())
	if !isProbe || out == nil {
		t.Fatalf("no answer: probe %v", isProbe)
	}
	want := append([]byte("OTL2"), nonce[:]...)
	want = append(want, 7)
	want = append(want, "eu-west"...)
	want = append(want, 7)
	want = append(want, "proxy-a"...)
	if !bytes.Equal(out, want) {
		t.Fatalf("answer %x, want %x", out, want)
	}
	echo, ok := DecodeLatencyEcho(out)
	if !ok || echo.Nonce != nonce || echo.Region != "eu-west" || echo.ProxyID != "proxy-a" {
		t.Fatalf("decoded %+v ok %v", echo, ok)
	}

	// The largest answer is still smaller than the probe: no amplification.
	long := string(bytes.Repeat([]byte("a"), LatencyIdentMax))
	big := newLatencyProber(LatencyProbeConfig{Region: long, ProxyID: long, PerIP: 1, Total: 1}, nil, time.Now())
	out, _ = big.answer(netip.MustParseAddrPort("192.0.2.1:5000"), probe, time.Now())
	if len(out) != LatencyEchoMaxLen || len(out) >= LatencyProbeLen {
		t.Fatalf("largest answer is %d bytes, probe %d", len(out), LatencyProbeLen)
	}

	// A proxy without an id answers an empty id.
	anon := newLatencyProber(LatencyProbeConfig{Region: "default", PerIP: 1, Total: 1}, nil, time.Now())
	out, _ = anon.answer(netip.MustParseAddrPort("192.0.2.1:5000"), probe, time.Now())
	if echo, ok := DecodeLatencyEcho(out); !ok || echo.ProxyID != "" || echo.Region != "default" {
		t.Fatalf("anonymous answer %+v ok %v", echo, ok)
	}

	for _, bad := range [][]byte{out[:len(out)-1], append(append([]byte{}, out...), 0), []byte("OTL2")} {
		if _, ok := DecodeLatencyEcho(bad); ok {
			t.Fatalf("decoded a malformed answer %x", bad)
		}
	}
}

func TestLatencyProbeRateLimits(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	lp := newLatencyProber(LatencyProbeConfig{Region: "eu-west", PerIP: 3, Total: 5}, m, now)
	probe := EncodeLatencyProbe([LatencyNonceLen]byte{})
	a := netip.MustParseAddrPort("192.0.2.1:5000")
	b := netip.MustParseAddrPort("192.0.2.2:5000")

	answered := func(from netip.AddrPort) int {
		n := 0
		for range 10 {
			if out, _ := lp.answer(from, probe, now); out != nil {
				n++
			}
		}
		return n
	}
	if got := answered(a); got != 3 {
		t.Fatalf("one source got %d answers in an instant, want its burst of 3", got)
	}
	if got := answered(b); got != 2 {
		t.Fatalf("a second source got %d answers, want the 2 the total had left", got)
	}
	if got := testutil.ToFloat64(m.LatencyProbeCounter(metrics.LatencyProbeLimited)); got != 15 {
		t.Fatalf("limited counter %v, want 15", got)
	}
	now = now.Add(time.Second)
	if got := answered(a); got != 3 {
		t.Fatalf("after a second the source got %d answers, want 3", got)
	}
}

// TestEndToEndLatencyProbe sends a real OTL1 to a running proxy: it answers with the
// nonce, region and id, opens no session, and ignores a truncated probe.
func TestEndToEndLatencyProbe(t *testing.T) {
	pub, _ := mustKey(t)
	fa := newFakeAllocator(t, pub, "proxy-key")
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	dir := directory.New(directory.Config{
		URL: fa.server.URL + "/internal/servers", Key: fa.key, Refresh: time.Hour,
		Client: fa.server.Client(), Metrics: m, Logger: discardLogger(),
	})
	auth := NewAuthenticator(AuthenticatorConfig{
		JWKSURL: fa.server.URL + "/.well-known/jwks.json", Issuer: testIssuer, Audience: testAudience,
		Leeway: TicketLeeway, RefreshInterval: 10 * time.Second, Client: fa.server.Client(),
		Logger: discardLogger(), Metrics: m,
	})
	p := New(Config{
		ListenAddr: "127.0.0.1:0", IdleTimeout: time.Minute, MaxSessions: 10,
		LatencyProbe: &LatencyProbeConfig{Region: "ap-southeast", ProxyID: "proxy-b", PerIP: 10, Total: 100},
	}, dir, auth, m, discardLogger())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = p.Run(ctx) }()
	<-p.Started()

	c := dialUDP(t, p.Addr().String())
	nonce := [LatencyNonceLen]byte{9, 8, 7, 6, 5, 4, 3, 2}
	echo, ok := DecodeLatencyEcho(sendAndRead(t, c, EncodeLatencyProbe(nonce)))
	if !ok || echo.Nonce != nonce || echo.Region != "ap-southeast" || echo.ProxyID != "proxy-b" {
		t.Fatalf("answer %+v ok %v", echo, ok)
	}
	if p.SessionCount() != 0 {
		t.Fatalf("a probe opened %d sessions", p.SessionCount())
	}

	// A truncated probe gets nothing, then a good one is still answered: the read sees it.
	if _, err := c.Write(EncodeLatencyProbe(nonce)[:100]); err != nil {
		t.Fatal(err)
	}
	nonce[0] = 42
	echo, ok = DecodeLatencyEcho(sendAndRead(t, c, EncodeLatencyProbe(nonce)))
	if !ok || echo.Nonce[0] != 42 {
		t.Fatalf("the answer after a truncated probe was %+v ok %v (the truncated one was answered?)", echo, ok)
	}
}
