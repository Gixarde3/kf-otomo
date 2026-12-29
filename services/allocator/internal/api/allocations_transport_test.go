package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
	"github.com/otomo-live/otomo/services/allocator/internal/testdb"
	"github.com/otomo-live/otomo/services/allocator/internal/token"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

const (
	e2eProxiedServer = "gs-proxied"
	e2eRoomServer    = "room-sg-1"

	e2ePartyProxied = "c0c0c0c0-0000-4000-8000-000000000001"
	e2ePartyRoom    = "d0d0d0d0-0000-4000-8000-000000000002"

	e2ePlayerA = "e0e0e0e0-0000-4000-8000-000000000003"
	e2ePlayerB = "f0f0f0f0-0000-4000-8000-000000000004"

	// e2eRoomRegisterBody is the wire body a room server sends at start-up: a transport
	// name, a host and the port triple, and no internal_addr because no otomo process
	// dials it.
	e2eRoomRegisterBody = `{"server_id":"room-sg-1","capacity":8,"transport":"photon",` +
		`"endpoint":{"host":"sg.rooms.example.com","ports":{"master":5055,"game":5056,"name":5058},"room":"kf-8f21"}}`
)

// newEndToEndHarness wires the registry routes and the allocation routes to one mux over a
// real database and a real issuer, which is the whole surface Session and a game server
// call. It skips without ALLOCATOR_TEST_DATABASE_URL, like every DB-backed test.
func newEndToEndHarness(t *testing.T) *harness {
	t.Helper()

	db := testdb.Open(t)
	p := pool.New(db, pool.Timings{HeartbeatTimeout: 30 * time.Second, ReservationTTL: time.Minute})

	session, game, proxy := keyText(1), keyText(101), keyText(201)
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleSession:    writeKeyFile(t, "session", session),
		servicekey.RoleGameServer: writeKeyFile(t, "game", game),
		servicekey.RoleProxy:      writeKeyFile(t, "proxy", proxy),
	})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate a signing key: %v", err)
	}
	issuer := token.NewIssuer(priv, "https://allocator.otomo.internal", "otomo:gameserver", time.Minute, nil)

	transports := transport.NewRegistry("ap-southeast-1",
		transport.NewUDP("play.example.com", 27000),
		transport.NewPhoton(),
	)

	mux := http.NewServeMux()
	RegisterServerRoutes(mux, keys, p)
	RegisterAllocationRoutes(mux, keys, p, issuer, transports, metrics.New(prometheus.NewRegistry(), nil), nil)

	return &harness{handler: mux, session: session, game: game, proxy: proxy}
}

// TestAllocateDescribesEachTransport is the acceptance test for the feature: one pool, two
// registrations, two allocations through the same route, and each answer carries the
// descriptor its own transport produces. It also pins what must not change — 201 for a
// fresh reservation and 200 for an idempotent retry — and checks the claim names the room
// server the client was sent to.
func TestAllocateDescribesEachTransport(t *testing.T) {
	h := newEndToEndHarness(t)

	// The proxied server registers the way every existing game server does: no
	// transport field at all.
	if status, body := h.post(t, registerPath, h.game,
		`{"server_id":"gs-proxied","internal_addr":"10.0.0.1:27015","capacity":8}`); status != http.StatusNoContent {
		t.Fatalf("register the proxied server: status %d (%s)", status, body)
	}
	if status, body := h.post(t, registerPath, h.game, e2eRoomRegisterBody); status != http.StatusNoContent {
		t.Fatalf("register the room server: status %d (%s)", status, body)
	}

	// The proxied party: the lowest-ordered free server is gs-proxied.
	status, body := h.do(t, http.MethodPost, allocationsPath, h.session, allocateBody(e2ePartyProxied, e2ePlayerA))
	if status != http.StatusCreated {
		t.Fatalf("allocate on the proxied server: status %d, want 201 (%s)", status, body)
	}
	var proxied allocationResponse
	if err := json.Unmarshal([]byte(body), &proxied); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, body)
	}
	if proxied.ServerID != e2eProxiedServer {
		t.Fatalf("server = %q, want %q", proxied.ServerID, e2eProxiedServer)
	}
	if got, want := proxied.Descriptor.Transport, transport.UDP; got != want {
		t.Errorf("transport = %q, want %q", got, want)
	}
	if proxied.Descriptor.Endpoint == nil ||
		proxied.Descriptor.Endpoint.Address != "play.example.com" || proxied.Descriptor.Endpoint.Port != 27000 {
		t.Errorf("endpoint = %+v, want the public Gameplay Proxy endpoint", proxied.Descriptor.Endpoint)
	}
	if !proxied.Descriptor.Proxied {
		t.Error("proxied = false, want true for otomo-udp")
	}
	if proxied.Descriptor.Region != "ap-southeast-1" {
		t.Errorf("region = %q, want the configured region", proxied.Descriptor.Region)
	}
	// The pre-descriptor pair is unchanged for this transport, which is what keeps an
	// existing client working.
	if proxied.Address != "play.example.com" || proxied.Port != 27000 {
		t.Errorf("address/port = %s:%d, want the public Gameplay Proxy endpoint", proxied.Address, proxied.Port)
	}

	// The room-server party takes the only server left.
	status, body = h.do(t, http.MethodPost, allocationsPath, h.session, allocateBody(e2ePartyRoom, e2ePlayerB))
	if status != http.StatusCreated {
		t.Fatalf("allocate on the room server: status %d, want 201 (%s)", status, body)
	}
	var room allocationResponse
	if err := json.Unmarshal([]byte(body), &room); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, body)
	}
	if room.ServerID != e2eRoomServer {
		t.Fatalf("server = %q, want %q", room.ServerID, e2eRoomServer)
	}
	if got, want := room.Descriptor.Transport, transport.Photon; got != want {
		t.Errorf("transport = %q, want %q", got, want)
	}
	if room.Descriptor.Host != "sg.rooms.example.com" {
		t.Errorf("host = %q, want the room server's", room.Descriptor.Host)
	}
	if room.Descriptor.Ports == nil ||
		*room.Descriptor.Ports != (transport.Ports{Master: 5055, Game: 5056, Name: 5058}) {
		t.Errorf("ports = %+v, want 5055/5056/5058", room.Descriptor.Ports)
	}
	if room.Descriptor.Room != "kf-8f21" {
		t.Errorf("room = %q, want kf-8f21", room.Descriptor.Room)
	}
	if room.Descriptor.Proxied {
		t.Error("proxied = true, want false: no otomo process is on the wire")
	}
	if room.Descriptor.Endpoint != nil {
		t.Errorf("endpoint = %+v, want none: the proxy is not this placement's transport", room.Descriptor.Endpoint)
	}
	// And the legacy pair is absent rather than wrong: there is no proxy address to give
	// a client of a transport the proxy does not carry.
	if room.Address != "" || room.Port != 0 {
		t.Errorf("address/port = %s:%d, want them omitted for photon", room.Address, room.Port)
	}
	if strings.Contains(body, `"address"`) {
		t.Errorf("the response body publishes an address for a photon placement: %s", body)
	}

	// The claim still names the placement: srv is the room server's id, alloc the
	// allocation. Admission is unchanged by the transport.
	claims := decodeClaim(t, room.Tickets[e2ePlayerB])
	if claims.Srv != e2eRoomServer {
		t.Errorf("srv = %q, want %q", claims.Srv, e2eRoomServer)
	}
	if claims.Alloc != room.AllocationID {
		t.Errorf("alloc = %q, want %q", claims.Alloc, room.AllocationID)
	}
	if claims.Subject != e2ePlayerB {
		t.Errorf("sub = %q, want %q", claims.Subject, e2ePlayerB)
	}

	// The idempotent retry answers 200 with the same descriptor, read from the server the
	// allocation holds rather than from a second pick.
	status, body = h.do(t, http.MethodPost, allocationsPath, h.session, allocateBody(e2ePartyRoom, e2ePlayerB))
	if status != http.StatusOK {
		t.Fatalf("retry: status %d, want 200 (%s)", status, body)
	}
	var retry allocationResponse
	if err := json.Unmarshal([]byte(body), &retry); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, body)
	}
	if retry.AllocationID != room.AllocationID {
		t.Errorf("retry allocation = %q, want %q", retry.AllocationID, room.AllocationID)
	}
	if retry.Descriptor.Transport != transport.Photon || retry.Descriptor.Host != "sg.rooms.example.com" {
		t.Errorf("retry descriptor = %+v, want the room server again", retry.Descriptor)
	}
}

// TestRegisterRefusesABadPhotonRecordOverTheWire pins the refusal a game server sees: 400
// with the COM-5 envelope, and a message naming the field, for a port that is missing or
// out of range and for a transport this Allocator does not serve. It runs without a
// database because the handler validates before it opens a transaction.
func TestRegisterRefusesABadPhotonRecordOverTheWire(t *testing.T) {
	h := newHarness(t, &fakeStore{})

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "a port out of range",
			body: `{"server_id":"room-sg-1","capacity":8,"transport":"photon",` +
				`"endpoint":{"host":"sg.rooms.example.com","ports":{"master":5055,"game":70000,"name":5058}}}`,
			want: "endpoint.ports.game 70000 must be between 1 and 65535",
		},
		{
			name: "no ports",
			body: `{"server_id":"room-sg-1","capacity":8,"transport":"photon",` +
				`"endpoint":{"host":"sg.rooms.example.com"}}`,
			want: "endpoint.ports is required",
		},
		{
			name: "an unknown transport",
			body: `{"server_id":"room-sg-1","capacity":8,"transport":"webrtc"}`,
			want: `transport "webrtc" is not a transport this allocator serves (accepted: otomo-udp, photon)`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := h.post(t, registerPath, h.game, tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", status, body)
			}
			env := decodeEnvelope(t, body)
			if env.Error.Code != "invalid_request" {
				t.Errorf("code = %q, want invalid_request", env.Error.Code)
			}
			// Logged rather than only asserted: the message is what a game server's
			// operator reads at start-up, so a run of this test prints the wording.
			t.Logf("400 %s: %s", env.Error.Code, env.Error.Message)
			if !strings.Contains(env.Error.Message, tc.want) {
				t.Errorf("message does not report %q: %s", tc.want, env.Error.Message)
			}
		})
	}
}

// decodeClaim reads a ticket's payload without verifying it. The payload is the wire
// contract this feature must not disturb, so a test asserts what it says.
func decodeClaim(t *testing.T, ticket string) token.Claims {
	t.Helper()
	parts := strings.Split(ticket, ".")
	if len(parts) != 3 {
		t.Fatalf("ticket is not a JWT: %q", ticket)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode the ticket payload: %v", err)
	}
	var claims token.Claims
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatalf("the ticket payload is not claims: %v (%s)", err, raw)
	}
	return claims
}
