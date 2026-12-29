package pool

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// The proxy registry (design/39 §3): placements of proxied transports bind to the least
// loaded healthy proxy of their region, and everything minted for them names it.

const (
	matchProxyOne = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	matchProxyTwo = "dddddddd-dddd-dddd-dddd-dddddddddddd"
	partyThree    = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
)

// proxyUp records a proxy heartbeat in region with maxSessions of capacity.
func proxyUp(t *testing.T, p *Pool, id, region string, maxSessions int, relay bool) {
	t.Helper()
	err := p.ProxyHeartbeat(t.Context(), ProxyReport{
		ProxyID: id, Region: region, Address: id + ".play.example.com", Port: 27000,
		MaxSessions: maxSessions, Relay: relay,
	})
	if err != nil {
		t.Fatalf("ProxyHeartbeat %q: %v", id, err)
	}
}

// ageProxy makes a proxy's last report older than the heartbeat timeout.
func ageProxy(t *testing.T, db *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := db.Exec(t.Context(), `UPDATE gameplay_proxy SET reported_at = now() - interval '1 hour' WHERE proxy_id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

func proxyOf(a Allocation) string {
	if a.Proxy == nil {
		return ""
	}
	return a.Proxy.ID
}

func TestValidateProxyReport(t *testing.T) {
	good := ProxyReport{ProxyID: "proxy-a", Region: "eu-west", Address: "203.0.113.7", Port: 27000, MaxSessions: 2000}
	if err := ValidateProxyReport(good); err != nil {
		t.Fatalf("a valid report was refused: %v", err)
	}
	for _, addr := range []string{"play.example.com", "2001:db8::7", "localhost"} {
		r := good
		r.Address = addr
		if err := ValidateProxyReport(r); err != nil {
			t.Errorf("address %q refused: %v", addr, err)
		}
	}
	cases := []struct {
		name  string
		edit  func(*ProxyReport)
		field string
	}{
		{"bad id", func(r *ProxyReport) { r.ProxyID = "Proxy A" }, "proxy_id"},
		{"bad region", func(r *ProxyReport) { r.Region = "" }, "region"},
		{"address with a port", func(r *ProxyReport) { r.Address = "play.example.com:27000" }, "address"},
		{"bracketed address", func(r *ProxyReport) { r.Address = "[2001:db8::7]" }, "address"},
		{"no address", func(r *ProxyReport) { r.Address = "" }, "address"},
		{"bad port", func(r *ProxyReport) { r.Port = 0 }, "port"},
		{"no capacity", func(r *ProxyReport) { r.MaxSessions = 0 }, "max_sessions"},
	}
	for _, tc := range cases {
		r := good
		tc.edit(&r)
		err := ValidateProxyReport(r)
		if err == nil || !strings.Contains(err.Error(), tc.field) {
			t.Errorf("%s: err = %v, want one naming %s", tc.name, err, tc.field)
		}
	}
}

// TestWithoutARegisteredProxyNothingIsBound is the compatibility case: a deployment whose
// proxy never registers places exactly as before, with no proxy in the allocation or its
// tickets.
func TestWithoutARegisteredProxyNothingIsBound(t *testing.T) {
	p, db := newPool(t)
	mustRegister(t, p, serverAlpha)
	// A proxy of another region does not make this region a fleet.
	proxyUp(t, p, "proxy-far", "far-away", 100, false)
	// Neither does a stale one of this region.
	proxyUp(t, p, "proxy-old", DefaultRegion, 100, false)
	ageProxy(t, db, "proxy-old")

	alloc, _, err := p.Allocate(t.Context(), partyOne, "", []string{playerA})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if alloc.Proxy != nil {
		t.Errorf("allocation bound to %+v without a healthy proxy in its region", alloc.Proxy)
	}
	b, err := p.TicketTarget(t.Context(), alloc.AllocationID, playerA)
	if err != nil || b.ProxyID != "" || b.ServerID != serverAlpha {
		t.Errorf("TicketTarget = %+v, %v; want %s and no proxy", b, err, serverAlpha)
	}
}

// TestPlacementsGoToTheLeastLoadedHealthyProxyOfTheRegion: two healthy proxies take
// placements in turn by load; a stale, a draining and another region's proxy never get one;
// a retry keeps its proxy; the ticket targets name it.
func TestPlacementsGoToTheLeastLoadedHealthyProxyOfTheRegion(t *testing.T) {
	p, db := newPool(t)
	p.WithRegion("eu-west")
	for _, id := range []string{serverAlpha, serverBeta, serverGamma, "gs-delta"} {
		mustRegister(t, p, id)
	}
	proxyUp(t, p, "proxy-a", "eu-west", 100, false)
	proxyUp(t, p, "proxy-b", "eu-west", 100, false)
	proxyUp(t, p, "proxy-c", "us-east", 1000, false)
	proxyUp(t, p, "proxy-d", "eu-west", 1000, false)
	ageProxy(t, db, "proxy-d")
	if err := p.ProxyHeartbeat(t.Context(), ProxyReport{ProxyID: "proxy-e", Region: "eu-west",
		Address: "203.0.113.9", Port: 27001, MaxSessions: 1000, Draining: true}); err != nil {
		t.Fatal(err)
	}

	first, _, err := p.Allocate(t.Context(), partyOne, "", []string{playerA, playerB})
	if err != nil {
		t.Fatalf("Allocate one: %v", err)
	}
	second, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchProxyOne, PlayerCount: 1})
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	// proxy-a carries 2 players and proxy-b 1: the next goes to b.
	third, _, err := p.Allocate(t.Context(), partyTwo, "", []string{playerC})
	if err != nil {
		t.Fatalf("Allocate two: %v", err)
	}
	if got := []string{proxyOf(first), proxyOf(second), proxyOf(third)}; got[0] != "proxy-a" || got[1] != "proxy-b" || got[2] != "proxy-b" {
		t.Fatalf("placements went to %v, want [proxy-a proxy-b proxy-b]", got)
	}
	if first.Proxy.Address != "proxy-a.play.example.com" || first.Proxy.Port != 27000 || first.Proxy.Region != "eu-west" {
		t.Errorf("bound proxy = %+v, want proxy-a's public address in eu-west", first.Proxy)
	}

	again, created, err := p.Allocate(t.Context(), partyOne, "", []string{playerA, playerB})
	if err != nil || created || proxyOf(again) != "proxy-a" || again.Proxy.Address != first.Proxy.Address {
		t.Errorf("retry = %+v created=%v err=%v; want the same allocation on proxy-a", again.Proxy, created, err)
	}
	b, err := p.TicketTarget(t.Context(), first.AllocationID, playerA)
	if err != nil || b.ProxyID != "proxy-a" || b.ProxyRegion != "eu-west" {
		t.Errorf("TicketTarget = %+v, %v; want proxy-a in eu-west", b, err)
	}
	mb, err := p.MatchTicketTarget(t.Context(), matchProxyOne)
	if err != nil || mb.ProxyID != "proxy-b" || mb.ProxyRegion != "eu-west" || mb.AllocationID != second.AllocationID {
		t.Errorf("MatchTicketTarget = %+v, %v; want proxy-b in eu-west", mb, err)
	}

	list, err := p.Proxies(t.Context(), "eu-west")
	if err != nil {
		t.Fatalf("Proxies: %v", err)
	}
	health := map[string]bool{}
	assigned := map[string]int{}
	for _, pi := range list {
		health[pi.ProxyID] = pi.Healthy
		assigned[pi.ProxyID] = pi.Assigned
		if pi.Region != "eu-west" {
			t.Errorf("Proxies(eu-west) answered %s of %s", pi.ProxyID, pi.Region)
		}
	}
	if len(list) != 4 || !health["proxy-a"] || !health["proxy-b"] || health["proxy-d"] || health["proxy-e"] {
		t.Errorf("health = %v, want a and b healthy, the stale d and draining e not", health)
	}
	if assigned["proxy-a"] != 2 || assigned["proxy-b"] != 2 {
		t.Errorf("assigned = %v, want 2 players on each", assigned)
	}
}

// TestAFullFleetIsNoCapacity: a region whose healthy proxies cannot take the players is
// refused, and the server the attempt had picked stays free.
func TestAFullFleetIsNoCapacity(t *testing.T) {
	p, db := newPool(t)
	mustRegister(t, p, serverAlpha)
	mustRegister(t, p, serverBeta)
	proxyUp(t, p, "proxy-small", DefaultRegion, 2, false)

	if _, _, err := p.Allocate(t.Context(), partyOne, "", []string{playerA, playerB}); err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	_, _, err := p.Allocate(t.Context(), partyTwo, "", []string{playerC})
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("Allocate on a full fleet = %v, want ErrNoCapacity", err)
	}
	if got := getServer(t, db, serverBeta).state; got != "free" {
		t.Errorf("the refused attempt left %s %s, want free", serverBeta, got)
	}

	// A proxy reporting more connected sessions than were assigned counts as that loaded.
	proxyUp(t, p, "proxy-busy", DefaultRegion, 10, false)
	if err := p.ProxyHeartbeat(t.Context(), ProxyReport{ProxyID: "proxy-busy", Region: DefaultRegion,
		Address: "proxy-busy.play.example.com", Port: 27000, MaxSessions: 10, Sessions: 10}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Allocate(t.Context(), partyThree, "", []string{playerC}); !errors.Is(err, ErrNoCapacity) {
		t.Errorf("Allocate onto a proxy reporting itself full = %v, want ErrNoCapacity", err)
	}
}

// TestAPhotonPlacementIsNeverBound: a room server is dialled directly; no proxy is in the
// path, so none is bound even in a fleet.
func TestAPhotonPlacementIsNeverBound(t *testing.T) {
	p, _ := newPool(t)
	if err := p.Register(t.Context(), Registration{ServerID: serverAlpha, Capacity: 8, Transport: transport.Photon,
		Endpoint: &transport.Target{Host: "rooms.example.com", Ports: transport.Ports{Master: 5055, Game: 5056, Name: 5058}}}); err != nil {
		t.Fatalf("Register photon: %v", err)
	}
	proxyUp(t, p, "proxy-a", DefaultRegion, 100, false)
	alloc, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchProxyTwo, PlayerCount: 2, Transport: transport.Photon})
	if err != nil {
		t.Fatalf("ReserveMatch photon: %v", err)
	}
	if alloc.Proxy != nil {
		t.Errorf("a photon placement was bound to %+v", alloc.Proxy)
	}
}

// TestARoomLivesOnARelayingProxy: in a fleet a room is bound to a proxy that relays and has
// room capacity, and only that relay's heartbeat keeps it; another relay listing it is told
// to close it.
func TestARoomLivesOnARelayingProxy(t *testing.T) {
	p, db := newRoomPool(t)
	proxyUp(t, p, "proxy-plain", DefaultRegion, 100, false)
	proxyUp(t, p, "proxy-relay", DefaultRegion, 100, true)
	proxyUp(t, p, "proxy-relay-full", DefaultRegion, 100, true)
	for id, rooms := range map[string]int{"proxy-relay": 2, "proxy-relay-full": 0, "relay-1": 5} {
		if _, err := p.RoomHeartbeat(t.Context(), RelayReport{RelayID: id, MaxRooms: rooms, RoomsFree: rooms}); err != nil {
			t.Fatal(err)
		}
	}

	alloc, _, err := p.ReserveMatch(t.Context(), roomMatch(matchProxyOne, 2, bare(playerA, playerB)))
	if err != nil {
		t.Fatalf("ReserveMatch room: %v", err)
	}
	if proxyOf(alloc) != "proxy-relay" {
		t.Fatalf("room bound to %q, want proxy-relay (the only relaying proxy with room)", proxyOf(alloc))
	}

	ended, err := p.RoomHeartbeat(t.Context(), RelayReport{RelayID: "proxy-relay-full", MaxRooms: 0,
		Rooms: []RoomReport{{RoomID: alloc.ServerID, PlayersConnected: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(ended) != 1 || ended[0] != alloc.ServerID {
		t.Errorf("another relay listing the room was told ended=%v, want the room", ended)
	}
	if got := serverState(t, db, alloc.ServerID); got != "reserved" {
		t.Errorf("another relay's report changed the room to %s", got)
	}
	ended, err = p.RoomHeartbeat(t.Context(), RelayReport{RelayID: "proxy-relay", MaxRooms: 2, RoomsFree: 1,
		Rooms: []RoomReport{{RoomID: alloc.ServerID, PlayersConnected: 1}}})
	if err != nil || len(ended) != 0 {
		t.Fatalf("the room's own relay: ended=%v err=%v", ended, err)
	}
	if got := serverState(t, db, alloc.ServerID); got != "busy" {
		t.Errorf("the room's own relay left it %s, want busy", got)
	}

	// proxy-relay has room for one more; then the fleet has none, and a room is refused
	// although relay-1 (an unregistered relay) still reports capacity.
	if _, _, err := p.ReserveMatch(t.Context(), roomMatch(matchProxyTwo, 2, bare(playerA, playerB))); err != nil {
		t.Fatalf("second room: %v", err)
	}
	_, _, err = p.ReserveMatch(t.Context(), roomMatch("ffffffff-ffff-ffff-ffff-ffffffffffff", 2, bare(playerA, playerB)))
	if !errors.Is(err, ErrNoCapacity) {
		t.Errorf("third room = %v, want ErrNoCapacity", err)
	}
}

// TestConcurrentReservationsNeverOverfillAProxy: the pick is serialised, so parallel
// reservations that each fit alone cannot together exceed a proxy's capacity.
func TestConcurrentReservationsNeverOverfillAProxy(t *testing.T) {
	p, _ := newPool(t)
	servers := []string{serverAlpha, serverBeta, serverGamma, "gs-delta", "gs-epsilon"}
	for _, id := range servers {
		mustRegister(t, p, id)
	}
	proxyUp(t, p, "proxy-a", DefaultRegion, 3, false)

	matches := []string{matchProxyOne, matchProxyTwo, partyOne, partyTwo, partyThree}
	errs := make(chan error, len(matches))
	for _, m := range matches {
		go func() {
			_, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: m, PlayerCount: 2})
			errs <- err
		}()
	}
	ok, full := 0, 0
	for range matches {
		switch err := <-errs; {
		case err == nil:
			ok++
		case errors.Is(err, ErrNoCapacity):
			full++
		default:
			t.Errorf("ReserveMatch: %v", err)
		}
	}
	if ok != 1 || full != len(matches)-1 {
		t.Errorf("%d reserved and %d refused, want 1 and %d (two players each on a 3-session proxy)", ok, full, len(matches)-1)
	}
}
