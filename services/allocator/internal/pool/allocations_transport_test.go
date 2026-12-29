package pool

import (
	"slices"
	"testing"

	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// TestAllocateCarriesTheServersTransport is the allocation half of the transport feature:
// two parties, two servers, one pool, one code path. The proxied placement carries the
// transport its record names and no target, and the room server placement carries the
// room server's host and port triple, so the api layer can describe each without knowing
// either transport.
func TestAllocateCarriesTheServersTransport(t *testing.T) {
	p, _ := newPool(t)
	// gs-alpha sorts before room-sg-1, so the first party takes the proxied server and
	// the second the room server without the test depending on insertion order.
	mustRegister(t, p, serverAlpha)
	if err := p.Register(t.Context(), testRoomServer()); err != nil {
		t.Fatalf("Register %q: %v", testRoomServer().ServerID, err)
	}

	ctx := t.Context()

	proxied, created, err := p.Allocate(ctx, partyOne, "", []string{playerA})
	if err != nil {
		t.Fatalf("Allocate on the proxied server: %v", err)
	}
	if !created {
		t.Error("created = false for a first allocation")
	}
	if proxied.ServerID != serverAlpha {
		t.Fatalf("server = %q, want %q", proxied.ServerID, serverAlpha)
	}
	if proxied.Transport != transport.UDP {
		t.Errorf("transport = %q, want %q", proxied.Transport, transport.UDP)
	}
	if proxied.Endpoint != nil {
		t.Errorf("endpoint = %+v, want none for a proxied placement", proxied.Endpoint)
	}

	room, created, err := p.Allocate(ctx, partyTwo, "", []string{playerB})
	if err != nil {
		t.Fatalf("Allocate on the room server: %v", err)
	}
	if !created {
		t.Error("created = false for a first allocation")
	}
	if room.ServerID != "room-sg-1" {
		t.Fatalf("server = %q, want room-sg-1", room.ServerID)
	}
	if room.Transport != transport.Photon {
		t.Errorf("transport = %q, want %q", room.Transport, transport.Photon)
	}
	want := transport.Target{
		Host:  "sg.rooms.example.com",
		Ports: transport.Ports{Master: 5055, Game: 5056, Name: 5058},
		Room:  "kf-8f21",
	}
	if room.Endpoint == nil || *room.Endpoint != want {
		t.Errorf("endpoint = %+v, want %+v", room.Endpoint, want)
	}

	// The idempotent retry is the path a repairing Session takes, so it has to answer
	// with the same placement — including the transport, which it reads from the server
	// the allocation holds rather than from this transaction's pick.
	retry, created, err := p.Allocate(ctx, partyTwo, "", []string{playerB})
	if err != nil {
		t.Fatalf("retry Allocate: %v", err)
	}
	if created {
		t.Error("created = true on a retry")
	}
	if retry.AllocationID != room.AllocationID {
		t.Errorf("retry allocation = %q, want %q", retry.AllocationID, room.AllocationID)
	}
	if retry.Transport != transport.Photon || retry.Endpoint == nil || *retry.Endpoint != want {
		t.Errorf("retry = %+v, want the room server placement", retry)
	}

	// The proxy's view: both servers are published, each with the transport that serves
	// it, so the proxy can leave out the one it is not.
	servers, err := p.ListServers(ctx)
	if err != nil {
		t.Fatalf("ListServers: %v", err)
	}
	if len(servers) != 2 {
		t.Fatalf("ListServers returned %d servers, want 2", len(servers))
	}
	var ids, transports []string
	for _, s := range servers {
		ids = append(ids, s.ServerID)
		transports = append(transports, s.Transport)
	}
	if want := []string{serverAlpha, "room-sg-1"}; !slices.Equal(ids, want) {
		t.Errorf("server ids = %v, want %v", ids, want)
	}
	if want := []string{transport.UDP, transport.Photon}; !slices.Equal(transports, want) {
		t.Errorf("transports = %v, want %v", transports, want)
	}
}

// TestRegisterKeepsTheRoomServersPorts checks the row itself, not only the allocation: a
// restart re-registers through the same path, and the ports a client is told must be the
// ones the record named rather than defaults the schema filled in.
func TestRegisterKeepsTheRoomServersPorts(t *testing.T) {
	p, db := newPool(t)
	if err := p.Register(t.Context(), testRoomServer()); err != nil {
		t.Fatalf("Register: %v", err)
	}

	var (
		transportName string
		host, room    string
		master, game  int
		namePort      int
	)
	err := db.QueryRow(t.Context(), `
		SELECT transport, COALESCE(room_host, ''), COALESCE(room_master_port, 0),
		       COALESCE(room_game_port, 0), COALESCE(room_name_port, 0), COALESCE(room, '')
		FROM game_server
		WHERE server_id = 'room-sg-1'`).
		Scan(&transportName, &host, &master, &game, &namePort, &room)
	if err != nil {
		t.Fatalf("read the room server row: %v", err)
	}
	if transportName != transport.Photon || host != "sg.rooms.example.com" || master != 5055 ||
		game != 5056 || namePort != 5058 || room != "kf-8f21" {
		t.Errorf("row = %q %q %d %d %d %q, want the registered room server",
			transportName, host, master, game, namePort, room)
	}

	// A proxied record leaves the room columns NULL, so a row never carries a half
	// endpoint that a later read could mistake for a room server's.
	mustRegister(t, p, serverAlpha)
	var nullHost bool
	if err := db.QueryRow(t.Context(), `
		SELECT transport, room_host IS NULL AND room_master_port IS NULL
		       AND room_game_port IS NULL AND room_name_port IS NULL AND room IS NULL
		FROM game_server
		WHERE server_id = $1`, serverAlpha).Scan(&transportName, &nullHost); err != nil {
		t.Fatalf("read the proxied server row: %v", err)
	}
	if transportName != transport.UDP || !nullHost {
		t.Errorf("proxied row = %q with room columns null=%t, want otomo-udp and no target", transportName, nullHost)
	}
}
