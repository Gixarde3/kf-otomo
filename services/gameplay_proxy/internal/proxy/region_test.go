package proxy

import (
	"context"
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/ticket"
)

func TestRegionOK(t *testing.T) {
	cases := []struct {
		proxy, claim string
		want         bool
	}{
		{"", "", true},
		{"", "eu", true},   // no PROXY_REGION: nothing to check against
		{"eu", "", true},   // a claim minted before claims carried a region
		{"eu", "eu", true}, // the same region
		{"eu", "sg", false},
		{"eu", "EU", false}, // regions are compared exactly, as the Allocator stamps them
	}
	for _, tc := range cases {
		if got := regionOK(tc.proxy, &ticket.Claims{Region: tc.claim}); got != tc.want {
			t.Errorf("regionOK(%q, claim region %q) = %v, want %v", tc.proxy, tc.claim, got, tc.want)
		}
	}
}

// issueInRegion is issue with the claim's region set, as the Allocator mints it.
func issueInRegion(t *testing.T, priv ed25519.PrivateKey, kid, srv, region string) string {
	t.Helper()
	claims := ticket.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    testIssuer,
			Audience:  jwt.ClaimStrings{testAudience},
			Subject:   testPlayer,
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ID:        randomJTI(t),
		},
		Alloc:  testAlloc,
		Srv:    srv,
		Region: region,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign ticket: %v", err)
	}
	return signed
}

// A dedicated server's ticket minted for one region is refused by a proxy in another, with
// relay mode off, and the refusal does not consume it: the same server's ticket for this
// proxy's region is accepted.
func TestEndToEndDedicatedTicketFromAnotherRegionIsRefused(t *testing.T) {
	pub, priv := mustKey(t)
	echo := startEcho(t)
	fa := newFakeAllocator(t, pub, "test-key-0123456789")
	fa.setServers(serverEntry{ServerID: "gs-1", InternalAddr: echo, State: "busy"})
	env := startTestEnv(t, fa, 30*time.Second, 100, nil)

	m := metrics.New(prometheus.NewRegistry())
	p := New(Config{ListenAddr: "127.0.0.1:0", IdleTimeout: 30 * time.Second, MaxSessions: 100, Region: "eu"},
		env.dir, env.auth, m, discardLogger())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = p.Run(ctx) }()
	select {
	case <-p.Started():
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not start")
	}

	kid := ticket.Thumbprint(pub)
	c := dialUDP(t, p.Addr().String())
	if got := string(handshake(t, c, issueInRegion(t, priv, kid, "gs-1", "sg"))); got != "OTNO\x01" {
		t.Fatalf("a ticket for region sg at a proxy in eu: answer = %q, want OTNO 1", got)
	}
	if n := p.SessionCount(); n != 0 {
		t.Fatalf("SessionCount = %d after a refused region, want 0", n)
	}
	if got := string(handshake(t, c, issueInRegion(t, priv, kid, "gs-1", "eu"))); got != "OTOK" {
		t.Fatalf("a ticket for this proxy's region: answer = %q, want OTOK", got)
	}
}
