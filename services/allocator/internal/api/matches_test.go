package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

const (
	matchesPath = "/internal/matches"
	matchID     = "d1000000-0000-4000-8000-000000000001"

	matchReserveBody = `{"match_id":"` + matchID + `","player_count":4,"transport":"photon"}`
)

// fakeMatchStore lets a test decide what the registry returns without a database. A nil
// function means "not called on this path".
type fakeMatchStore struct {
	reserve      func(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error)
	release      func(ctx context.Context, allocationID string) error
	ticketTarget func(ctx context.Context, matchID string) (string, string, error)
	// ticketProxy is the proxy MatchTicketTarget reports the match bound to.
	ticketProxy string
	allocation  func(ctx context.Context, matchID string) (pool.AllocationInfo, error)
}

func (f *fakeMatchStore) MatchAllocation(ctx context.Context, matchID string) (pool.AllocationInfo, error) {
	if f.allocation == nil {
		return pool.AllocationInfo{}, pool.ErrNotFound
	}
	return f.allocation(ctx, matchID)
}

func (f *fakeMatchStore) ReserveMatch(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
	if f.reserve == nil {
		return pool.Allocation{}, false, nil
	}
	return f.reserve(ctx, req)
}

func (f *fakeMatchStore) Release(ctx context.Context, allocationID string) error {
	if f.release == nil {
		return nil
	}
	return f.release(ctx, allocationID)
}

// matchHarness is a mux with every internal route mounted and one key per role, so a test
// can drive the match routes and the role matrix can drive all of them from one place.
type matchHarness struct {
	handler http.Handler
	tokens  map[servicekey.Role]string
	metrics *metrics.Metrics
	issuer  *fakeIssuer
}

// newMatchHarness builds the full route table. The stores other than the match one are
// fakes that answer "nothing", because these tests only assert the match routes.
func newMatchHarness(t *testing.T, matches MatchStore) *matchHarness {
	t.Helper()

	paths := make(map[servicekey.Role]string, len(servicekey.Roles))
	tokens := make(map[servicekey.Role]string, len(servicekey.Roles))
	for i, role := range servicekey.Roles {
		// A distinct 32-byte secret per role: LoadKeys refuses two roles sharing one.
		token := keyText(byte(1 + i*100))
		tokens[role] = token
		paths[role] = writeKeyFile(t, string(role), token)
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}

	m := metrics.New(prometheus.NewRegistry(), nil)
	transports := transport.NewRegistry(testRegion,
		transport.NewUDP("play.example.com", 27000),
		transport.NewPhoton(),
	)

	issuer := &fakeIssuer{}
	mux := http.NewServeMux()
	RegisterInternalRoutes(mux, keys, RouteDeps{
		Servers:     &fakeStore{},
		Allocations: &fakeAllocationStore{},
		Matches:     matches,
		Issuer:      issuer,
		Transports:  transports,
		Metrics:     m,
		Log:         nil,
		Rooms:       &fakeRoomStore{},
		Subjects:    fakeSubjectStore{},
		Proxies:     &fakeProxyStore{},
	})
	return &matchHarness{handler: mux, tokens: tokens, metrics: m, issuer: issuer}
}

// do drives a request through the mux as role, with an optional body.
func (h *matchHarness) do(t *testing.T, method, path string, role servicekey.Role, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token, ok := h.tokens[role]; ok {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// matchAnswer decodes the reserve response far enough to assert the descriptor.
func matchAnswer(t *testing.T, body string) struct {
	AllocationID string               `json:"allocation_id"`
	MatchID      string               `json:"match_id"`
	ServerID     string               `json:"server_id"`
	Status       string               `json:"status"`
	PlayerCount  int                  `json:"player_count"`
	Descriptor   transport.Descriptor `json:"descriptor"`
} {
	t.Helper()
	var got struct {
		AllocationID string               `json:"allocation_id"`
		MatchID      string               `json:"match_id"`
		ServerID     string               `json:"server_id"`
		Status       string               `json:"status"`
		PlayerCount  int                  `json:"player_count"`
		Descriptor   transport.Descriptor `json:"descriptor"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body is not the match answer: %v (%s)", err, body)
	}
	return got
}

// TestReserveMatchAnswersWithThePhotonDescriptor is the shape the Matchmaker hands to a
// client: transport, region, host, the master/game/name triple and proxied=false, and
// nothing that pretends an otomo proxy is in the path.
func TestReserveMatchAnswersWithThePhotonDescriptor(t *testing.T) {
	store := &fakeMatchStore{
		reserve: func(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
			return pool.Allocation{
				AllocationID: allocID,
				ServerID:     "room-sg-1",
				Status:       "reserved",
				Transport:    transport.Photon,
				Endpoint: &transport.Target{
					Host:  "sg.rooms.example.com",
					Ports: transport.Ports{Master: 5055, Game: 5056, Name: 5058},
				},
			}, true, nil
		},
	}
	h := newMatchHarness(t, store)

	status, body := h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker, matchReserveBody)
	if status != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", status, body)
	}

	got := matchAnswer(t, body)
	if got.AllocationID != allocID || got.MatchID != matchID || got.ServerID != "room-sg-1" {
		t.Errorf("identity = %+v", got)
	}
	if got.PlayerCount != 4 || got.Status != "reserved" {
		t.Errorf("player_count/status = %d/%q", got.PlayerCount, got.Status)
	}
	if got.Descriptor.Transport != transport.Photon {
		t.Errorf("descriptor.transport = %q, want photon", got.Descriptor.Transport)
	}
	if got.Descriptor.Region != testRegion {
		t.Errorf("descriptor.region = %q, want %q", got.Descriptor.Region, testRegion)
	}
	if got.Descriptor.Host != "sg.rooms.example.com" {
		t.Errorf("descriptor.host = %q", got.Descriptor.Host)
	}
	if got.Descriptor.Ports == nil || got.Descriptor.Ports.Master != 5055 ||
		got.Descriptor.Ports.Game != 5056 || got.Descriptor.Ports.Name != 5058 {
		t.Errorf("descriptor.ports = %+v, want 5055/5056/5058", got.Descriptor.Ports)
	}
	if got.Descriptor.Proxied {
		t.Error("descriptor.proxied = true, want false for a room server")
	}
	if got.Descriptor.Endpoint != nil {
		t.Errorf("descriptor.endpoint = %+v, want none for photon", got.Descriptor.Endpoint)
	}

	// The response carries no per-player tickets: a match allocation is made before the
	// Matchmaker has a roster, and MA-2's claims belong with it.
	for _, field := range []string{`"tickets"`, `"address"`, `"port"`} {
		if strings.Contains(body, field) {
			t.Errorf("body carries %s, want the descriptor only (%s)", field, body)
		}
	}
}

// TestReserveMatchAnswersWithTheProxiedDescriptor keeps otomo-udp working through the same
// handler: the proxy's public address in the descriptor's endpoint.
func TestReserveMatchAnswersWithTheProxiedDescriptor(t *testing.T) {
	store := &fakeMatchStore{
		reserve: func(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
			return pool.Allocation{AllocationID: allocID, ServerID: "gs-alpha", Status: "reserved", Transport: transport.UDP}, true, nil
		},
	}
	h := newMatchHarness(t, store)

	status, body := h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker,
		`{"match_id":"`+matchID+`","player_count":4}`)
	if status != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", status, body)
	}
	got := matchAnswer(t, body)
	if got.Descriptor.Transport != transport.UDP || !got.Descriptor.Proxied {
		t.Errorf("descriptor = %+v, want otomo-udp and proxied", got.Descriptor)
	}
	if got.Descriptor.Endpoint == nil || got.Descriptor.Endpoint.Address != "play.example.com" || got.Descriptor.Endpoint.Port != 27000 {
		t.Errorf("descriptor.endpoint = %+v, want the proxy's public address", got.Descriptor.Endpoint)
	}
}

// TestReserveMatchPassesTheCanonicalTransportName pins the default: an empty transport
// means otomo-udp, so the store filters on a name a registration also wrote.
func TestReserveMatchPassesTheCanonicalTransportName(t *testing.T) {
	var seen pool.MatchReservation
	store := &fakeMatchStore{
		reserve: func(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
			seen = req
			return pool.Allocation{AllocationID: allocID, ServerID: "gs-alpha", Status: "reserved"}, true, nil
		},
	}
	h := newMatchHarness(t, store)

	if status, body := h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker,
		`{"match_id":"`+matchID+`","player_count":4}`); status != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", status, body)
	}
	if seen.Transport != transport.UDP {
		t.Errorf("store got transport %q, want %q", seen.Transport, transport.UDP)
	}
	if seen.MatchID != matchID || seen.PlayerCount != 4 {
		t.Errorf("store got %+v", seen)
	}
}

// TestReserveMatchRefusalsAreDistinguishable is criterion five of the ticket: a caller has
// to tell "no capacity" (retry later) from "unknown transport" (never going to work) from
// a malformed request, and each has a stable code.
func TestReserveMatchRefusalsAreDistinguishable(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		store  *fakeMatchStore
		status int
		code   string
	}{
		{
			name:   "unknown transport",
			body:   `{"match_id":"` + matchID + `","player_count":4,"transport":"quic"}`,
			store:  &fakeMatchStore{},
			status: http.StatusBadRequest,
			code:   "unknown_transport",
		},
		{
			name:   "match id is not a uuid",
			body:   `{"match_id":"match-1","player_count":4}`,
			store:  &fakeMatchStore{},
			status: http.StatusBadRequest,
			code:   "invalid_request",
		},
		{
			name:   "player count out of range",
			body:   `{"match_id":"` + matchID + `","player_count":0}`,
			store:  &fakeMatchStore{},
			status: http.StatusBadRequest,
			code:   "invalid_request",
		},
		{
			name:   "misspelled field",
			body:   `{"match_id":"` + matchID + `","players":4}`,
			store:  &fakeMatchStore{},
			status: http.StatusBadRequest,
			code:   "invalid_request",
		},
		{
			name: "no capacity",
			body: matchReserveBody,
			store: &fakeMatchStore{reserve: func(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
				return pool.Allocation{}, false, pool.ErrNoCapacity
			}},
			status: http.StatusServiceUnavailable,
			code:   "no_capacity",
		},
		{
			name: "match conflict",
			body: matchReserveBody,
			store: &fakeMatchStore{reserve: func(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
				return pool.Allocation{}, false, pool.ErrMatchConflict
			}},
			status: http.StatusConflict,
			code:   "match_conflict",
		},
		{
			name: "store failure",
			body: matchReserveBody,
			store: &fakeMatchStore{reserve: func(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
				return pool.Allocation{}, false, errors.New("boom: postgres connection refused")
			}},
			status: http.StatusInternalServerError,
			code:   "internal_error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newMatchHarness(t, tc.store)
			status, body := h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker, tc.body)
			if status != tc.status {
				t.Fatalf("status = %d, want %d (%s)", status, tc.status, body)
			}
			if code := decodeEnvelope(t, body).Error.Code; code != tc.code {
				t.Errorf("code = %q, want %q", code, tc.code)
			}
			if strings.Contains(body, "postgres") || strings.Contains(body, "boom") {
				t.Errorf("body leaks the store error: %s", body)
			}
		})
	}
}

// TestReserveMatchRetryAnswers200 is the idempotent path: the same match asking again is
// 200 with the same allocation, not a second reservation.
func TestReserveMatchRetryAnswers200(t *testing.T) {
	store := &fakeMatchStore{
		reserve: func(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
			return pool.Allocation{AllocationID: allocID, ServerID: "gs-alpha", Status: "reserved", Transport: transport.UDP}, false, nil
		},
	}
	h := newMatchHarness(t, store)

	status, body := h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker, matchReserveBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}
	if got := matchAnswer(t, body); got.AllocationID != allocID {
		t.Errorf("allocation_id = %q, want the existing one", got.AllocationID)
	}
}

// TestReleaseAllocation covers the release route: 204 with the id passed through, 404 for
// an allocation that does not exist, 400 for an id that is not a UUID.
func TestReleaseAllocation(t *testing.T) {
	path := "/internal/allocations/" + allocID

	t.Run("released", func(t *testing.T) {
		var seen string
		h := newMatchHarness(t, &fakeMatchStore{release: func(ctx context.Context, id string) error {
			seen = id
			return nil
		}})
		status, body := h.do(t, http.MethodDelete, path, servicekey.RoleMatchmaker, "")
		if status != http.StatusNoContent {
			t.Fatalf("status = %d, want 204 (%s)", status, body)
		}
		if seen != allocID {
			t.Errorf("store got %q, want %q", seen, allocID)
		}
	})

	t.Run("unknown allocation", func(t *testing.T) {
		h := newMatchHarness(t, &fakeMatchStore{release: func(ctx context.Context, id string) error {
			return pool.ErrNotFound
		}})
		status, body := h.do(t, http.MethodDelete, path, servicekey.RoleMatchmaker, "")
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (%s)", status, body)
		}
		if code := decodeEnvelope(t, body).Error.Code; code != "not_found" {
			t.Errorf("code = %q, want not_found", code)
		}
	})

	t.Run("not a uuid", func(t *testing.T) {
		h := newMatchHarness(t, &fakeMatchStore{})
		status, body := h.do(t, http.MethodDelete, "/internal/allocations/nope", servicekey.RoleMatchmaker, "")
		if status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", status, body)
		}
		if code := decodeEnvelope(t, body).Error.Code; code != "invalid_request" {
			t.Errorf("code = %q, want invalid_request", code)
		}
	})
}

func (f *fakeMatchStore) MatchTicketTarget(ctx context.Context, matchID string) (pool.TicketBinding, error) {
	if f.ticketTarget == nil {
		return pool.TicketBinding{AllocationID: routeAllocationID, ServerID: "gs-alpha", ProxyID: f.ticketProxy}, nil
	}
	allocationID, serverID, err := f.ticketTarget(ctx, matchID)
	return pool.TicketBinding{AllocationID: allocationID, ServerID: serverID, ProxyID: f.ticketProxy}, err
}

// TestReserveMatchRegion: a request may name the region it wants, which must be this
// Allocator's own; another region is refused before anything is reserved (design/43 §3).
func TestReserveMatchRegion(t *testing.T) {
	var got []string
	store := &fakeMatchStore{reserve: func(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error) {
		got = append(got, req.Region)
		return pool.Allocation{AllocationID: allocID, ServerID: "rs-1", Status: "reserved", Transport: transport.Photon,
			Endpoint: &transport.Target{Host: "rs.example", Ports: transport.Ports{Master: 5055, Game: 5056, Name: 5058}}}, true, nil
	}}
	h := newMatchHarness(t, store)
	body := func(region string) string {
		return `{"match_id":"` + matchID + `","player_count":4,"transport":"photon","region":"` + region + `"}`
	}

	if status, raw := h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker, body(testRegion)); status != http.StatusCreated {
		t.Fatalf("own region: %d %s", status, raw)
	}
	if status, raw := h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker, matchReserveBody); status != http.StatusCreated {
		t.Fatalf("no region: %d %s", status, raw)
	}
	status, raw := h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker, body("us-east"))
	if status != http.StatusBadRequest || !strings.Contains(raw, `"region_not_served"`) {
		t.Fatalf("another region: %d %s, want 400 region_not_served", status, raw)
	}
	status, raw = h.do(t, http.MethodPost, matchesPath, servicekey.RoleMatchmaker, body("Not A Region"))
	if status != http.StatusBadRequest || !strings.Contains(raw, `"invalid_request"`) {
		t.Fatalf("malformed region: %d %s, want 400 invalid_request", status, raw)
	}
	if len(got) != 2 || got[0] != testRegion || got[1] != "" {
		t.Fatalf("the store saw regions %q, want [%s, \"\"] and nothing for the refusals", got, testRegion)
	}
}
