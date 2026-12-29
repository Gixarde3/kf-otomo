package api

import (
	"context"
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
	"github.com/otomo-live/otomo/services/allocator/internal/token"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

const (
	testRoomID   = "room-0123456789abcdef0123456789abcdef"
	testHostID   = "0a000000-0000-4000-8000-00000000000a"
	testClientID = "0b000000-0000-4000-8000-00000000000b"
)

// fakeRoomStore answers "nothing" unless a test sets a func.
type fakeRoomStore struct {
	allocate  func(ctx context.Context, req pool.PartyRequest) (pool.Allocation, bool, error)
	hostOf    func(ctx context.Context, allocationID string) (string, string, error)
	heartbeat func(ctx context.Context, r pool.RelayReport) ([]string, error)
	ended     func(ctx context.Context, roomID, reason string) error
	events    []pool.RoomEvent
}

func (f *fakeRoomStore) AllocateParty(ctx context.Context, req pool.PartyRequest) (pool.Allocation, bool, error) {
	if f.allocate == nil {
		return pool.Allocation{}, false, pool.ErrNoCapacity
	}
	return f.allocate(ctx, req)
}

func (f *fakeRoomStore) HostOf(ctx context.Context, allocationID string) (string, string, error) {
	if f.hostOf == nil {
		return "", "", nil
	}
	return f.hostOf(ctx, allocationID)
}

func (f *fakeRoomStore) RoomHeartbeat(ctx context.Context, r pool.RelayReport) ([]string, error) {
	if f.heartbeat == nil {
		return nil, nil
	}
	return f.heartbeat(ctx, r)
}

func (f *fakeRoomStore) RoomEnded(ctx context.Context, roomID, reason string) error {
	if f.ended == nil {
		return nil
	}
	return f.ended(ctx, roomID, reason)
}

func (f *fakeRoomStore) RecordRoomEvents(_ context.Context, events []pool.RoomEvent) error {
	f.events = append(f.events, events...)
	return nil
}

// hostIssuer is a fakeIssuer that can also mint host claims, and remembers the jkt.
type hostIssuer struct {
	fakeIssuer
	jkt string
}

func (h *hostIssuer) IssueHost(playerID, allocationID, serverID string, bind token.Bind, jkt string) (string, time.Time, error) {
	h.jkt = jkt
	h.proxies = append(h.proxies, bind.ProxyID)
	return "host-ticket-" + playerID, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), nil
}

// p2pHarness mounts every route with p2p on: the p2p_host module and a room store.
func p2pHarness(t *testing.T, matches *fakeMatchStore, rooms *fakeRoomStore, issuer TicketIssuer) *matchHarness {
	t.Helper()
	paths := map[servicekey.Role]string{}
	tokens := map[servicekey.Role]string{}
	for i, role := range servicekey.Roles {
		tok := keyText(byte(1 + i*100))
		tokens[role] = tok
		paths[role] = writeKeyFile(t, string(role), tok)
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	m := metrics.New(prometheus.NewRegistry(), nil)
	mux := http.NewServeMux()
	RegisterInternalRoutes(mux, keys, RouteDeps{
		Servers:     &fakeStore{},
		Allocations: &fakeAllocationStore{},
		Matches:     matches,
		Issuer:      issuer,
		Transports: transport.NewRegistry(testRegion,
			transport.NewUDP("play.example.com", 27000),
			transport.NewPhoton(),
			transport.NewP2PHost("play.example.com", 27000),
		),
		Metrics: m,
		Rooms:   rooms,
	})
	return &matchHarness{handler: mux, tokens: tokens, metrics: m}
}

func roomTicketTarget(context.Context, string) (string, string, error) {
	return routeAllocationID, testRoomID, nil
}

func roomHost(context.Context, string) (string, string, error) {
	return transport.P2PHost, testHostID, nil
}

func newHostKey(t *testing.T) (string, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(pub), token.Thumbprint(pub)
}

func TestReserveMatchOnARoomAnswersTheHost(t *testing.T) {
	var got pool.MatchReservation
	h := p2pHarness(t, &fakeMatchStore{reserve: func(_ context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
		got = req
		return pool.Allocation{AllocationID: routeAllocationID, ServerID: testRoomID, Status: "reserved",
			Transport: transport.P2PHost, HostPlayerID: testHostID}, true, nil
	}}, &fakeRoomStore{}, &hostIssuer{})

	body := `{"match_id":"` + matchID + `","player_count":4,"transport":"p2p_host","fallback_transport":"otomo-udp",
		"host_candidates":[{"player_id":"` + testHostID + `","opt_in":true,"can_host":true,"rtt_ms":30,"loss_pct":0,"tested_at":"2026-11-07T10:00:00Z"},{"player_id":"` + testClientID + `"}],
		"host_policy":{"max_host_rtt_ms":90}}`
	status, resp := h.do(t, http.MethodPost, "/internal/matches", servicekey.RoleMatchmaker, body)
	if status != http.StatusCreated {
		t.Fatalf("status = %d: %s", status, resp)
	}
	if len(got.Host.Candidates) != 2 || got.Host.Fallback != transport.UDP || got.Host.Policy == nil || *got.Host.Policy.MaxHostRTTms != 90 {
		t.Fatalf("store got %+v", got.Host)
	}
	want := `"descriptor":{"transport":"p2p_host","region":"ap-southeast-1","endpoint":{"address":"play.example.com","port":27000},"room":"` +
		testRoomID + `","host_player_id":"` + testHostID + `","proxied":true}`
	if !strings.Contains(resp, want) || !strings.Contains(resp, `"host_player_id":"`+testHostID+`","`) {
		t.Fatalf("answer =\n%s\nwant it to contain\n%s", resp, want)
	}
}

func TestReserveMatchNoHostIs409(t *testing.T) {
	h := p2pHarness(t, &fakeMatchStore{reserve: func(context.Context, pool.MatchReservation) (pool.Allocation, bool, error) {
		return pool.Allocation{}, false, &pool.NoHostError{Refused: map[string]string{testHostID: "did not opt in"}}
	}}, &fakeRoomStore{}, &hostIssuer{})
	status, resp := h.do(t, http.MethodPost, "/internal/matches", servicekey.RoleMatchmaker,
		`{"match_id":"`+matchID+`","player_count":2,"transport":"p2p_host","host_candidates":[{"player_id":"`+testHostID+`"}]}`)
	if status != http.StatusConflict || !strings.Contains(resp, `"no_host"`) {
		t.Fatalf("status = %d: %s", status, resp)
	}
}

func TestReserveMatchValidatesHostFields(t *testing.T) {
	h := p2pHarness(t, &fakeMatchStore{}, &fakeRoomStore{}, &hostIssuer{})
	for name, body := range map[string]string{
		"no candidates":        `{"match_id":"` + matchID + `","player_count":2,"transport":"p2p_host"}`,
		"too big":              `{"match_id":"` + matchID + `","player_count":9,"transport":"p2p_host","host_candidates":[{"player_id":"` + testHostID + `"}]}`,
		"candidates on udp":    `{"match_id":"` + matchID + `","player_count":2,"host_candidates":[{"player_id":"` + testHostID + `"}]}`,
		"unknown fallback":     `{"match_id":"` + matchID + `","player_count":2,"transport":"p2p_host","fallback_transport":"webrtc","host_candidates":[{"player_id":"` + testHostID + `"}]}`,
		"p2p as its fallback":  `{"match_id":"` + matchID + `","player_count":2,"transport":"p2p_host","fallback_transport":"p2p_host","host_candidates":[{"player_id":"` + testHostID + `"}]}`,
		"absurd rtt in policy": `{"match_id":"` + matchID + `","player_count":2,"transport":"p2p_host","host_policy":{"max_host_rtt_ms":0},"host_candidates":[{"player_id":"` + testHostID + `"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if status, resp := h.do(t, http.MethodPost, "/internal/matches", servicekey.RoleMatchmaker, body); status != http.StatusBadRequest {
				t.Fatalf("status = %d: %s", status, resp)
			}
		})
	}
}

// TestP2PIsUnknownWithTheFlagOff: without the module the transport is refused the way any
// unserved one is.
func TestP2PIsUnknownWithTheFlagOff(t *testing.T) {
	h := newMatchHarness(t, &fakeMatchStore{})
	status, resp := h.do(t, http.MethodPost, "/internal/matches", servicekey.RoleMatchmaker,
		`{"match_id":"`+matchID+`","player_count":2,"transport":"p2p_host","host_candidates":[{"player_id":"`+testHostID+`"}]}`)
	if status != http.StatusBadRequest || !strings.Contains(resp, "unknown_transport") {
		t.Fatalf("status = %d: %s", status, resp)
	}
}

func TestMatchTicketHostRules(t *testing.T) {
	key, jkt := newHostKey(t)
	issuer := &hostIssuer{}
	h := p2pHarness(t, &fakeMatchStore{ticketTarget: roomTicketTarget}, &fakeRoomStore{hostOf: roomHost}, issuer)
	path := "/internal/matches/" + matchID + "/tickets"

	cases := []struct {
		name, body, code string
		status           int
	}{
		{"host with key gets a host claim", `{"player_id":"` + testHostID + `","host_key":"` + key + `"}`, "", http.StatusOK},
		{"host without key", `{"player_id":"` + testHostID + `"}`, "host_key_required", http.StatusConflict},
		{"client with key", `{"player_id":"` + testClientID + `","host_key":"` + key + `"}`, "not_host", http.StatusForbidden},
		{"client without key", `{"player_id":"` + testClientID + `"}`, "", http.StatusOK},
		{"malformed key", `{"player_id":"` + testHostID + `","host_key":"short"}`, "invalid_request", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, resp := h.do(t, http.MethodPost, path, servicekey.RoleMatchmaker, tc.body)
			if status != tc.status || (tc.code != "" && !strings.Contains(resp, `"`+tc.code+`"`)) {
				t.Fatalf("status = %d: %s", status, resp)
			}
		})
	}
	if issuer.jkt != jkt {
		t.Fatalf("host claim jkt = %q, want the key's thumbprint %q", issuer.jkt, jkt)
	}
	// The client's answer was a client claim, not a host one.
	_, resp := h.do(t, http.MethodPost, path, servicekey.RoleMatchmaker, `{"player_id":"`+testClientID+`"}`)
	if !strings.Contains(resp, `"ticket":"ticket-`) {
		t.Fatalf("client answer = %s", resp)
	}
}

func TestHostKeyOnADedicatedMatchIsNotP2P(t *testing.T) {
	key, _ := newHostKey(t)
	h := p2pHarness(t, &fakeMatchStore{ticketTarget: roomTicketTarget}, &fakeRoomStore{hostOf: func(context.Context, string) (string, string, error) {
		return transport.UDP, "", nil
	}}, &hostIssuer{})
	status, resp := h.do(t, http.MethodPost, "/internal/matches/"+matchID+"/tickets", servicekey.RoleMatchmaker,
		`{"player_id":"`+testHostID+`","host_key":"`+key+`"}`)
	if status != http.StatusConflict || !strings.Contains(resp, `"not_p2p"`) {
		t.Fatalf("status = %d: %s", status, resp)
	}
}

func TestPartyAllocationOnARoomOmitsTheHostTicket(t *testing.T) {
	var got pool.PartyRequest
	rooms := &fakeRoomStore{allocate: func(_ context.Context, req pool.PartyRequest) (pool.Allocation, bool, error) {
		got = req
		return pool.Allocation{AllocationID: routeAllocationID, ServerID: testRoomID, Status: "reserved",
			Transport: transport.P2PHost, HostPlayerID: testHostID}, true, nil
	}}
	h := p2pHarness(t, &fakeMatchStore{}, rooms, &hostIssuer{})
	body := `{"party_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","player_ids":["` + testHostID + `","` + testClientID + `"],
		"leader_id":"` + testClientID + `","transport":"p2p_host","host_candidates":[{"player_id":"` + testHostID + `"}]}`
	status, resp := h.do(t, http.MethodPost, "/internal/allocations", servicekey.RoleSession, body)
	if status != http.StatusCreated {
		t.Fatalf("status = %d: %s", status, resp)
	}
	var answer struct {
		Tickets      map[string]string `json:"tickets"`
		HostPlayerID string            `json:"host_player_id"`
	}
	if err := json.Unmarshal([]byte(resp), &answer); err != nil {
		t.Fatal(err)
	}
	if _, ok := answer.Tickets[testHostID]; ok || len(answer.Tickets) != 1 || answer.HostPlayerID != testHostID {
		t.Fatalf("answer = %+v", answer)
	}
	if got.Host.LeaderID != testClientID || got.Transport != transport.P2PHost {
		t.Fatalf("store got %+v", got)
	}
	// A candidate outside the party is a 400.
	bad := strings.Replace(body, `"host_candidates":[{"player_id":"`+testHostID+`"}]`, `"host_candidates":[{"player_id":"0c000000-0000-4000-8000-00000000000c"}]`, 1)
	if status, resp := h.do(t, http.MethodPost, "/internal/allocations", servicekey.RoleSession, bad); status != http.StatusBadRequest {
		t.Fatalf("outsider candidate: %d %s", status, resp)
	}
}

func TestRelayRoutes(t *testing.T) {
	var gotReason string
	rooms := &fakeRoomStore{
		heartbeat: func(_ context.Context, r pool.RelayReport) ([]string, error) {
			return []string{"room-ffffffffffffffffffffffffffffffff"}, nil
		},
		ended: func(_ context.Context, roomID, reason string) error {
			gotReason = reason
			if roomID != testRoomID {
				return pool.ErrNotFound
			}
			return nil
		},
	}
	h := p2pHarness(t, &fakeMatchStore{}, rooms, &hostIssuer{})

	status, resp := h.do(t, http.MethodPost, "/internal/rooms/heartbeat", servicekey.RoleProxy,
		`{"relay_id":"default","max_rooms":25,"rooms_free":24,"rooms":[{"room_id":"`+testRoomID+`","host_attached":true,"players_connected":2}]}`)
	if status != http.StatusOK || resp != `{"ended":["room-ffffffffffffffffffffffffffffffff"]}`+"\n" {
		t.Fatalf("heartbeat = %d %q", status, resp)
	}
	if status, _ := h.do(t, http.MethodPost, "/internal/rooms/heartbeat", servicekey.RoleProxy,
		`{"relay_id":"default","max_rooms":2,"rooms_free":3}`); status != http.StatusBadRequest {
		t.Fatalf("rooms_free > max_rooms: %d", status)
	}

	if status, resp := h.do(t, http.MethodPost, "/internal/rooms/"+testRoomID+"/ended", servicekey.RoleProxy, `{"reason":"host_lost"}`); status != http.StatusNoContent || gotReason != "host_lost" {
		t.Fatalf("ended = %d %s (%q)", status, resp, gotReason)
	}
	if status, _ := h.do(t, http.MethodPost, "/internal/rooms/"+testRoomID+"/ended", servicekey.RoleProxy, `{"reason":"crashed"}`); status != http.StatusBadRequest {
		t.Fatalf("bad reason: %d", status)
	}
	if status, _ := h.do(t, http.MethodPost, "/internal/rooms/room-ffffffffffffffffffffffffffffffff/ended", servicekey.RoleProxy, `{"reason":"ended"}`); status != http.StatusNotFound {
		t.Fatalf("unknown room: %d", status)
	}
	if status, _ := h.do(t, http.MethodPost, "/internal/rooms/gs-alpha/ended", servicekey.RoleProxy, `{"reason":"ended"}`); status != http.StatusBadRequest {
		t.Fatalf("server id as room: %d", status)
	}

	// The game-server key cannot end a room.
	if status, _ := h.do(t, http.MethodPost, "/internal/rooms/"+testRoomID+"/ended", servicekey.RoleGameServer, `{"reason":"ended"}`); status != http.StatusForbidden {
		t.Fatalf("gameserver key: %d", status)
	}

	status, _ = h.do(t, http.MethodPost, "/internal/rooms/events", servicekey.RoleProxy,
		`{"events":[{"room_id":"`+testRoomID+`","type":"joined","player_id":"`+testClientID+`","at":"2026-11-07T10:00:00Z"}]}`)
	if status != http.StatusAccepted || len(rooms.events) != 1 {
		t.Fatalf("events = %d, recorded %d", status, len(rooms.events))
	}
}
