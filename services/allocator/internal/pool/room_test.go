package pool

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/allocator/internal/hostselect"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// newRoomPool is a registry with p2p enabled and a policy that lets id-only candidates
// host, so a test names players without building probe profiles.
func newRoomPool(t *testing.T) (*Pool, *pgxpool.Pool) {
	t.Helper()
	p, db := newPool(t)
	policy := hostselect.DefaultPolicy()
	policy.AllowUnprofiled = true
	p.WithP2P(P2PConfig{Selector: hostselect.Default{}, Policy: policy})
	return p, db
}

// relayUp records a relay heartbeat that can carry maxRooms rooms.
func relayUp(t *testing.T, p *Pool, maxRooms int) {
	t.Helper()
	if _, err := p.RoomHeartbeat(t.Context(), RelayReport{RelayID: "relay-1", MaxRooms: maxRooms, RoomsFree: maxRooms}); err != nil {
		t.Fatalf("RoomHeartbeat: %v", err)
	}
}

func bare(ids ...string) []hostselect.Candidate {
	out := make([]hostselect.Candidate, 0, len(ids))
	for _, id := range ids {
		out = append(out, hostselect.Candidate{PlayerID: id})
	}
	return out
}

func roomMatch(matchID string, players int, cands []hostselect.Candidate) MatchReservation {
	return MatchReservation{MatchID: matchID, PlayerCount: players, Transport: transport.P2PHost,
		Host: HostRequest{Candidates: cands}}
}

func serverState(t *testing.T, db *pgxpool.Pool, serverID string) string {
	t.Helper()
	var state string
	if err := db.QueryRow(t.Context(), `SELECT state FROM game_server WHERE server_id = $1`, serverID).Scan(&state); err != nil {
		t.Fatalf("read state of %q: %v", serverID, err)
	}
	return state
}

func TestReserveRoomNeedsALiveRelay(t *testing.T) {
	p, _ := newRoomPool(t)
	_, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 4, bare(playerA, playerB)))
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("ReserveMatch with no relay = %v, want ErrNoCapacity", err)
	}
}

func TestReserveRoomCreatesARoomWithAHost(t *testing.T) {
	p, db := newRoomPool(t)
	relayUp(t, p, 25)

	alloc, created, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 4, bare(playerB, playerA)))
	if err != nil || !created {
		t.Fatalf("ReserveMatch = %v, created %v", err, created)
	}
	if !transport.IsRoomID(alloc.ServerID) || alloc.Transport != transport.P2PHost {
		t.Fatalf("placement = %q on %q, want a room", alloc.ServerID, alloc.Transport)
	}
	if alloc.HostPlayerID != playerA {
		t.Fatalf("host = %q, want the lowest id %q", alloc.HostPlayerID, playerA)
	}
	if got := serverState(t, db, alloc.ServerID); got != "reserved" {
		t.Errorf("room row state = %q, want reserved", got)
	}

	// The retry is idempotent and answers the same room and host.
	again, created, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 4, bare(playerB, playerA)))
	if err != nil || created || again.ServerID != alloc.ServerID || again.HostPlayerID != playerA {
		t.Fatalf("retry = %+v created %v err %v", again, created, err)
	}

	// The directory names the room with its host and slots.
	servers, err := p.ListServers(t.Context())
	if err != nil {
		t.Fatalf("ListServers: %v", err)
	}
	var found bool
	for _, s := range servers {
		if s.ServerID == alloc.ServerID {
			found = true
			if s.Room == nil || s.Room.HostPlayerID != playerA || s.Room.MaxSlots != 3 || s.Room.AllocationID != alloc.AllocationID {
				t.Fatalf("directory room = %+v", s.Room)
			}
		}
	}
	if !found {
		t.Fatal("the room is not in the directory")
	}

	tr, host, err := p.HostOf(t.Context(), alloc.AllocationID)
	if err != nil || tr != transport.P2PHost || host != playerA {
		t.Fatalf("HostOf = %q %q %v", tr, host, err)
	}
}

func TestReserveRoomRefusesWithoutAnEligibleHost(t *testing.T) {
	p, _ := newPool(t)
	p.WithP2P(P2PConfig{Selector: hostselect.Default{}, Policy: hostselect.DefaultPolicy()})
	relayUp(t, p, 25)

	_, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 2, bare(playerA, playerB)))
	var nh *NoHostError
	if !errors.Is(err, ErrNoHost) || !errors.As(err, &nh) || len(nh.Refused) != 2 {
		t.Fatalf("ReserveMatch = %v, want ErrNoHost naming both refusals", err)
	}

	// With a fallback the same match lands on a dedicated server in the same request.
	mustRegisterCapacity(t, p, serverAlpha, 8)
	req := roomMatch(matchOne, 2, bare(playerA, playerB))
	req.Host.Fallback = transport.UDP
	alloc, created, err := p.ReserveMatch(t.Context(), req)
	if err != nil || !created || alloc.ServerID != serverAlpha || alloc.Transport != transport.UDP {
		t.Fatalf("fallback = %+v created %v err %v", alloc, created, err)
	}
	// And its retry is the same placement, not a conflict.
	if again, _, err := p.ReserveMatch(t.Context(), req); err != nil || again.ServerID != serverAlpha {
		t.Fatalf("fallback retry = %+v %v", again, err)
	}
}

func TestReserveRoomRespectsTheRelayCap(t *testing.T) {
	p, _ := newRoomPool(t)
	relayUp(t, p, 1)
	if _, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 2, bare(playerA, playerB))); err != nil {
		t.Fatalf("first room: %v", err)
	}
	if _, _, err := p.ReserveMatch(t.Context(), roomMatch(matchTwo, 2, bare(playerA, playerB))); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("second room on a one-room relay = %v, want ErrNoCapacity", err)
	}
}

// TestARoomIsNeverOfferedAsFree is the property migration 00007 exists for: however a room
// ends, its row goes dead, and neither a party launch nor a dedicated match can take it.
func TestARoomIsNeverOfferedAsFree(t *testing.T) {
	p, db := newRoomPool(t)
	relayUp(t, p, 25)
	alloc, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 2, bare(playerA, playerB)))
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	if err := p.Release(t.Context(), alloc.AllocationID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if got := serverState(t, db, alloc.ServerID); got != "dead" {
		t.Fatalf("released room state = %q, want dead", got)
	}
	// A direct write cannot free it either.
	if _, err := db.Exec(t.Context(), `UPDATE game_server SET state = 'free' WHERE server_id = $1`, alloc.ServerID); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := serverState(t, db, alloc.ServerID); got != "dead" {
		t.Fatalf("room state after SET free = %q, want dead", got)
	}
	// A party launch with no server finds nothing rather than the room.
	if _, _, err := p.Allocate(t.Context(), partyOne, "", []string{playerA}); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("party Allocate = %v, want ErrNoCapacity", err)
	}
}

func TestRoomExpiresWhenNobodyHosts(t *testing.T) {
	p, db := newRoomPool(t)
	relayUp(t, p, 25)
	alloc, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 2, bare(playerA, playerB)))
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	if _, err := db.Exec(t.Context(), `UPDATE allocation SET expires_at = now() - interval '1 second' WHERE allocation_id = $1::uuid`, alloc.AllocationID); err != nil {
		t.Fatalf("age reservation: %v", err)
	}
	if n, err := p.ExpireReservations(t.Context()); err != nil || n != 1 {
		t.Fatalf("ExpireReservations = %d, %v", n, err)
	}
	if got := serverState(t, db, alloc.ServerID); got != "dead" {
		t.Fatalf("expired room state = %q, want dead", got)
	}
}

func TestRoomHeartbeatActivatesAndEnds(t *testing.T) {
	p, db := newRoomPool(t)
	relayUp(t, p, 25)
	alloc, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 4, bare(playerA, playerB)))
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	ghost := "room-00000000000000000000000000000000"
	ended, err := p.RoomHeartbeat(t.Context(), RelayReport{RelayID: "relay-1", MaxRooms: 25, RoomsFree: 24,
		Rooms: []RoomReport{{RoomID: alloc.ServerID, HostAttached: true, PlayersConnected: 1}, {RoomID: ghost}}})
	if err != nil {
		t.Fatalf("RoomHeartbeat: %v", err)
	}
	if len(ended) != 1 || ended[0] != ghost {
		t.Fatalf("ended = %v, want only the unknown room", ended)
	}
	info, err := p.Get(t.Context(), alloc.AllocationID)
	if err != nil || info.Status != "active" || info.HostPlayerID == nil || *info.HostPlayerID != playerA {
		t.Fatalf("after first players: %+v %v", info, err)
	}
	if got := serverState(t, db, alloc.ServerID); got != "busy" {
		t.Fatalf("room state = %q, want busy", got)
	}

	if err := p.RoomEnded(t.Context(), alloc.ServerID, RoomHostLost); err != nil {
		t.Fatalf("RoomEnded: %v", err)
	}
	// Idempotent.
	if err := p.RoomEnded(t.Context(), alloc.ServerID, RoomHostLost); err != nil {
		t.Fatalf("RoomEnded retry: %v", err)
	}
	info, _ = p.Get(t.Context(), alloc.AllocationID)
	if info.Status != "ended" || info.EndReason == nil || *info.EndReason != "host_lost" {
		t.Fatalf("after host_lost: %+v", info)
	}
	var pending bool
	if err := db.QueryRow(t.Context(), `SELECT callback_pending FROM allocation WHERE allocation_id = $1::uuid`, alloc.AllocationID).Scan(&pending); err != nil || !pending {
		t.Fatalf("callback_pending = %v %v, want the outbox to carry host_lost", pending, err)
	}
	// A heartbeat that still lists it is told it ended.
	ended, _ = p.RoomHeartbeat(t.Context(), RelayReport{RelayID: "relay-1", MaxRooms: 25, RoomsFree: 25,
		Rooms: []RoomReport{{RoomID: alloc.ServerID}}})
	if len(ended) != 1 {
		t.Fatalf("ended = %v, want the room just ended", ended)
	}
}

func TestRoomEndedRefusesAServer(t *testing.T) {
	p, _ := newRoomPool(t)
	mustRegister(t, p, serverAlpha)
	if err := p.RoomEnded(t.Context(), serverAlpha, RoomEndedNormally); !errors.Is(err, ErrNotRoom) {
		t.Fatalf("RoomEnded on a server = %v, want ErrNotRoom", err)
	}
	if err := p.RoomEnded(t.Context(), "room-11111111111111111111111111111111", RoomEndedNormally); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RoomEnded on nothing = %v, want ErrNotFound", err)
	}
}

// TestAGameServerCannotTouchARoom: the shared gameserver key cannot register over, heartbeat
// or end a room.
func TestAGameServerCannotTouchARoom(t *testing.T) {
	p, _ := newRoomPool(t)
	relayUp(t, p, 25)
	alloc, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 2, bare(playerA, playerB)))
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	if err := p.Register(t.Context(), Registration{ServerID: alloc.ServerID, InternalAddr: "10.0.0.1:1", Capacity: 2}); err == nil {
		t.Fatal("a registration took a room id")
	}
	if _, err := p.Heartbeat(t.Context(), alloc.ServerID, 2); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("Heartbeat on a room = %v", err)
	}
	if err := p.Ended(t.Context(), alloc.ServerID, alloc.AllocationID); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("Ended on a room = %v", err)
	}
	if err := p.Register(t.Context(), Registration{ServerID: "gs-x", InternalAddr: "10.0.0.1:1", Capacity: 2, Transport: transport.P2PHost}); err == nil {
		t.Fatal("a server registered as p2p_host")
	}
}

func TestHostStatsBarAnUnreliableHost(t *testing.T) {
	p, db := newRoomPool(t)
	relayUp(t, p, 25)
	// Five rooms hosted by playerA, all lost: reliability 1/7 < 0.6, so barred.
	for i := 0; i < 5; i++ {
		alloc, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 2, bare(playerA)))
		if err != nil {
			t.Fatalf("room %d: %v", i, err)
		}
		if err := p.RoomEnded(t.Context(), alloc.ServerID, RoomHostLost); err != nil {
			t.Fatalf("end room %d: %v", i, err)
		}
	}
	alloc, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 2, bare(playerA, playerB)))
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	if alloc.HostPlayerID != playerB {
		t.Fatalf("host = %q, want %q because %q lost its last five rooms", alloc.HostPlayerID, playerB, playerA)
	}
	_ = db
}

func TestAllocatePartyOnARoom(t *testing.T) {
	p, _ := newRoomPool(t)
	relayUp(t, p, 25)
	alloc, created, err := p.AllocateParty(t.Context(), PartyRequest{
		PartyID: partyOne, LeaderID: playerB, PlayerIDs: []string{playerA, playerB},
		Transport: transport.P2PHost, Host: HostRequest{Candidates: bare(playerA, playerB)},
	})
	if err != nil || !created {
		t.Fatalf("AllocateParty = %v", err)
	}
	// Ties go to the leader.
	if alloc.HostPlayerID != playerB {
		t.Fatalf("host = %q, want the leader", alloc.HostPlayerID)
	}
	// A host candidate outside the party is refused.
	if err := ValidateHostRequest(HostRequest{Candidates: bare(playerC)}, []string{playerA, playerB}, 2); err == nil {
		t.Fatal("a candidate outside the party was accepted")
	}
	// The same party asking for another transport while the room is live is a conflict.
	if _, _, err := p.AllocateParty(t.Context(), PartyRequest{PartyID: partyOne, PlayerIDs: []string{playerA, playerB}, Transport: transport.UDP}); !errors.Is(err, ErrAllocationConflict) {
		t.Fatalf("transport change = %v, want ErrAllocationConflict", err)
	}
}

// TestPartyTransportFilter closes the design 31 finding: a party that names a transport
// only lands on that transport.
func TestPartyTransportFilter(t *testing.T) {
	p, _ := newPool(t)
	if err := p.Register(t.Context(), testRoomServer()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, _, err := p.AllocateParty(t.Context(), PartyRequest{PartyID: partyOne, PlayerIDs: []string{playerA}, Transport: transport.UDP}); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("otomo-udp party with only a photon server = %v, want ErrNoCapacity", err)
	}
	mustRegister(t, p, serverAlpha)
	alloc, _, err := p.AllocateParty(t.Context(), PartyRequest{PartyID: partyOne, PlayerIDs: []string{playerA}, Transport: transport.UDP})
	if err != nil || alloc.ServerID != serverAlpha {
		t.Fatalf("AllocateParty = %+v %v", alloc, err)
	}
}

func TestRecordRoomEvents(t *testing.T) {
	p, db := newRoomPool(t)
	relayUp(t, p, 25)
	alloc, _, err := p.ReserveMatch(t.Context(), roomMatch(matchOne, 2, bare(playerA, playerB)))
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	up, down := int64(100), int64(200)
	now := time.Now()
	if err := p.RecordRoomEvents(t.Context(), []RoomEvent{
		{RoomID: alloc.ServerID, Type: "host_ready", PlayerID: playerA, At: now},
		{RoomID: alloc.ServerID, Type: "left", PlayerID: playerB, At: now, FirstAt: &now, BytesUp: &up, BytesDown: &down},
	}); err != nil {
		t.Fatalf("RecordRoomEvents: %v", err)
	}
	var n int
	if err := db.QueryRow(t.Context(), `SELECT count(*) FROM room_event WHERE allocation_id = $1::uuid`, alloc.AllocationID).Scan(&n); err != nil || n != 2 {
		t.Fatalf("events recorded = %d %v", n, err)
	}
	if err := ValidateRoomEvents([]RoomEvent{{RoomID: alloc.ServerID, Type: "teleported", At: now}}); err == nil {
		t.Fatal("an unknown event type was accepted")
	}
}

func TestValidateHostRequestSizes(t *testing.T) {
	if err := ValidateHostRequest(HostRequest{Candidates: bare(playerA)}, nil, 1); err != nil {
		t.Errorf("a solo room was refused: %v", err)
	}
	if err := ValidateHostRequest(HostRequest{Candidates: bare(playerA)}, []string{playerA}, 1); err != nil {
		t.Errorf("a solo room with its roster was refused: %v", err)
	}
	if err := ValidateHostRequest(HostRequest{Candidates: bare(playerA)}, nil, 0); err == nil {
		t.Error("an empty room was accepted")
	}
	if err := ValidateHostRequest(HostRequest{Candidates: bare(playerA)}, nil, 9); err == nil {
		t.Error("a nine-player room was accepted")
	}
	if err := ValidateHostRequest(HostRequest{Candidates: bare(playerA), Fallback: transport.P2PHost}, nil, 2); err == nil {
		t.Error("p2p_host as its own fallback was accepted")
	}
}
