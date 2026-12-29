package proxy

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/ticket"
)

// The proxy binding (design/39 §3.4): a ticket's prx names the one registered proxy that
// may accept it.

func named(id string, acceptUnbound bool) func(*AuthenticatorConfig) {
	return func(c *AuthenticatorConfig) {
		c.ProxyID = id
		c.AcceptUnbound = acceptUnbound
	}
}

// TestAnUnregisteredProxyIsUnchangedAndRefusesBoundTickets: a proxy without PROXY_ID
// accepts the tickets it always accepted and refuses one minted for a registered proxy.
func TestAnUnregisteredProxyIsUnchangedAndRefusesBoundTickets(t *testing.T) {
	pub, priv := mustKey(t)
	echo := startEcho(t)
	fa := newFakeAllocator(t, pub, "test-key-0123456789")
	fa.setServers(serverEntry{ServerID: "gs-1", InternalAddr: echo, State: "busy"})
	env := startTestEnv(t, fa, 30*time.Second, 100, nil)
	kid := ticket.Thumbprint(pub)

	if got := string(handshake(t, dialUDP(t, env.addr), issue(t, priv, kid, "gs-1", time.Now().Add(time.Minute)))); got != "OTOK" {
		t.Errorf("unbound ticket = %q, want OTOK", got)
	}
	if got := string(handshake(t, dialUDP(t, env.addr), issueVia(t, priv, kid, "gs-1", "proxy-a", time.Now().Add(time.Minute)))); got != "OTNO\x01" {
		t.Errorf("ticket bound to proxy-a = %q, want OTNO 1", got)
	}
	if got := testutil.ToFloat64(env.metrics.HandshakeCounter(metrics.ResultWrongProxy)); got != 1 {
		t.Errorf("wrong_proxy handshakes = %v, want 1", got)
	}
	if got := testutil.ToFloat64(env.metrics.UnboundTicketsCounter()); got != 0 {
		t.Errorf("an unregistered proxy counted %v unbound tickets, want 0", got)
	}
}

// TestARegisteredProxyAcceptsOnlyItsOwnTickets covers the three cases at a proxy with an
// id: its own tickets, another proxy's, and unbound ones with and without the deprecated
// PROXY_ACCEPT_UNBOUND_TICKETS.
func TestARegisteredProxyAcceptsOnlyItsOwnTickets(t *testing.T) {
	pub, priv := mustKey(t)
	echo := startEcho(t)
	fa := newFakeAllocator(t, pub, "test-key-0123456789")
	fa.setServers(serverEntry{ServerID: "gs-1", InternalAddr: echo, State: "busy"})
	kid := ticket.Thumbprint(pub)
	exp := time.Now().Add(time.Minute)

	lenient := startTestEnvWith(t, fa, 30*time.Second, 100, nil, named("proxy-a", true))
	if got := string(handshake(t, dialUDP(t, lenient.addr), issueVia(t, priv, kid, "gs-1", "proxy-a", exp))); got != "OTOK" {
		t.Errorf("own ticket = %q, want OTOK", got)
	}
	if got := string(handshake(t, dialUDP(t, lenient.addr), issueVia(t, priv, kid, "gs-1", "proxy-b", exp))); got != "OTNO\x01" {
		t.Errorf("proxy-b's ticket = %q, want OTNO 1", got)
	}
	if got := string(handshake(t, dialUDP(t, lenient.addr), issue(t, priv, kid, "gs-1", exp))); got != "OTOK" {
		t.Errorf("unbound ticket with unbound tickets accepted = %q, want OTOK", got)
	}
	if got := testutil.ToFloat64(lenient.metrics.UnboundTicketsCounter()); got != 1 {
		t.Errorf("unbound tickets counted = %v, want 1", got)
	}

	strict := startTestEnvWith(t, fa, 30*time.Second, 100, nil, named("proxy-a", false))
	if got := string(handshake(t, dialUDP(t, strict.addr), issue(t, priv, kid, "gs-1", exp))); got != "OTNO\x01" {
		t.Errorf("unbound ticket with unbound tickets refused = %q, want OTNO 1", got)
	}
	if got := string(handshake(t, dialUDP(t, strict.addr), issueVia(t, priv, kid, "gs-1", "proxy-a", exp))); got != "OTOK" {
		t.Errorf("own ticket at the strict proxy = %q, want OTOK", got)
	}
	if got := testutil.ToFloat64(strict.metrics.HandshakeCounter(metrics.ResultWrongProxy)); got != 1 {
		t.Errorf("wrong_proxy handshakes = %v, want 1", got)
	}
}

// TestABoundTicketIsSingleUseAcrossTheFleet is why the per-process replay guard is enough:
// two proxies run side by side, and a ticket bound to proxy-a is accepted once, at
// proxy-a, from one address. A copy presented from another address is refused by
// proxy-a's own guard (reused), and at proxy-b from any address (wrong proxy), although
// proxy-b's guard has never seen it.
func TestABoundTicketIsSingleUseAcrossTheFleet(t *testing.T) {
	pub, priv := mustKey(t)
	echo := startEcho(t)
	fa := newFakeAllocator(t, pub, "test-key-0123456789")
	fa.setServers(serverEntry{ServerID: "gs-1", InternalAddr: echo, State: "busy"})
	kid := ticket.Thumbprint(pub)

	a := startTestEnvWith(t, fa, 30*time.Second, 100, nil, named("proxy-a", false))
	b := startTestEnvWith(t, fa, 30*time.Second, 100, nil, named("proxy-b", false))
	tok := issueVia(t, priv, kid, "gs-1", "proxy-a", time.Now().Add(time.Minute))

	player := dialUDP(t, a.addr)
	if got := string(handshake(t, player, tok)); got != "OTOK" {
		t.Fatalf("first presentation at proxy-a = %q, want OTOK", got)
	}
	if got := string(sendAndRead(t, player, []byte("hello"))); got != "hello" {
		t.Errorf("forwarded echo = %q, want hello", got)
	}
	if got := string(handshake(t, dialUDP(t, a.addr), tok)); got != "OTNO\x03" {
		t.Errorf("a copy at proxy-a = %q, want OTNO 3 (reused)", got)
	}
	for i := range 2 {
		if got := string(handshake(t, dialUDP(t, b.addr), tok)); got != "OTNO\x01" {
			t.Errorf("copy %d at proxy-b = %q, want OTNO 1 (not this proxy's)", i+1, got)
		}
	}
	if n := b.proxy.SessionCount(); n != 0 {
		t.Errorf("proxy-b opened %d sessions for proxy-a's ticket", n)
	}
}

// TestAnUnboundTicketIsTheDeprecatedGap documents what PROXY_ACCEPT_UNBOUND_TICKETS costs
// in a fleet: two proxies that both accept unbound tickets each keep their own replay
// guard, so one unbound ticket can be accepted once at each. Turning the option off on
// every proxy closes it.
func TestAnUnboundTicketIsTheDeprecatedGap(t *testing.T) {
	pub, priv := mustKey(t)
	echo := startEcho(t)
	fa := newFakeAllocator(t, pub, "test-key-0123456789")
	fa.setServers(serverEntry{ServerID: "gs-1", InternalAddr: echo, State: "busy"})
	kid := ticket.Thumbprint(pub)

	a := startTestEnvWith(t, fa, 30*time.Second, 100, nil, named("proxy-a", true))
	b := startTestEnvWith(t, fa, 30*time.Second, 100, nil, named("proxy-b", true))
	tok := issue(t, priv, kid, "gs-1", time.Now().Add(time.Minute))

	if got := string(handshake(t, dialUDP(t, a.addr), tok)); got != "OTOK" {
		t.Fatalf("unbound ticket at proxy-a = %q, want OTOK", got)
	}
	if got := string(handshake(t, dialUDP(t, b.addr), tok)); got != "OTOK" {
		t.Errorf("the same unbound ticket at proxy-b = %q; the deprecated path accepts it again", got)
	}
}
