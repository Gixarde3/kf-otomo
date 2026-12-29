package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// fakeProxyStore records heartbeats and answers a fixed fleet.
type fakeProxyStore struct {
	reports []pool.ProxyReport
	list    []pool.ProxyInfo
	region  string
	err     error
}

func (f *fakeProxyStore) ProxyHeartbeat(_ context.Context, r pool.ProxyReport) error {
	f.reports = append(f.reports, r)
	return f.err
}

func (f *fakeProxyStore) Proxies(_ context.Context, region string) ([]pool.ProxyInfo, error) {
	f.region = region
	return f.list, f.err
}

// proxyHarness mounts the whole table with a proxy store, every role holding a key.
func proxyHarness(t *testing.T, proxies ProxyStore, allocations AllocationStore, issuer TicketIssuer) *matchHarness {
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
		Allocations: allocations,
		Matches:     &fakeMatchStore{},
		Issuer:      issuer,
		Transports:  transport.NewRegistry(testRegion, transport.NewUDP("play.example.com", 27000), transport.NewPhoton()),
		Metrics:     m,
		Proxies:     proxies,
	})
	return &matchHarness{handler: mux, tokens: tokens, metrics: m}
}

const proxyReportBody = `{"proxy_id":"proxy-a","region":"eu-west","address":"203.0.113.7","port":27001,` +
	`"max_sessions":2000,"sessions":12,"relay":true,"draining":false}`

func TestProxyHeartbeatRecordsTheReport(t *testing.T) {
	store := &fakeProxyStore{}
	h := proxyHarness(t, store, &fakeAllocationStore{}, &fakeIssuer{})

	status, body := h.do(t, http.MethodPost, "/internal/proxies/heartbeat", servicekey.RoleProxy, proxyReportBody)
	if status != http.StatusOK || strings.TrimSpace(body) != "{}" {
		t.Fatalf("heartbeat = %d %s, want 200 {}", status, body)
	}
	want := pool.ProxyReport{ProxyID: "proxy-a", Region: "eu-west", Address: "203.0.113.7", Port: 27001,
		MaxSessions: 2000, Sessions: 12, Relay: true}
	if len(store.reports) != 1 || store.reports[0] != want {
		t.Errorf("recorded %+v, want %+v", store.reports, want)
	}

	for _, role := range []servicekey.Role{servicekey.RoleSession, servicekey.RoleGameServer, servicekey.RoleMatchmaker} {
		if status, _ := h.do(t, http.MethodPost, "/internal/proxies/heartbeat", role, proxyReportBody); status != http.StatusForbidden {
			t.Errorf("heartbeat with the %s key = %d, want 403", role, status)
		}
	}
	bad := strings.Replace(proxyReportBody, `"port":27001`, `"port":0`, 1)
	if status, body := h.do(t, http.MethodPost, "/internal/proxies/heartbeat", servicekey.RoleProxy, bad); status != http.StatusBadRequest {
		t.Errorf("a bad port = %d %s, want 400", status, body)
	}
	if len(store.reports) != 1 {
		t.Error("an invalid report reached the store")
	}

	store.err = errors.New("db down")
	if status, _ := h.do(t, http.MethodPost, "/internal/proxies/heartbeat", servicekey.RoleProxy, proxyReportBody); status != http.StatusInternalServerError {
		t.Errorf("a store failure = %d, want 500", status)
	}
}

func TestListProxiesAnswersTheRegionsFleet(t *testing.T) {
	store := &fakeProxyStore{list: []pool.ProxyInfo{{ProxyID: "proxy-a", Region: "eu-west", Address: "203.0.113.7",
		Port: 27001, MaxSessions: 2000, Assigned: 4, Healthy: true, ReportedAt: time.Unix(1795000000, 0).UTC()}}}
	h := proxyHarness(t, store, &fakeAllocationStore{}, &fakeIssuer{})

	status, body := h.do(t, http.MethodGet, "/internal/proxies?region=eu-west", servicekey.RoleMatchmaker, "")
	if status != http.StatusOK {
		t.Fatalf("list = %d %s", status, body)
	}
	var got struct {
		Proxies []map[string]any `json:"proxies"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if store.region != "eu-west" || len(got.Proxies) != 1 || got.Proxies[0]["proxy_id"] != "proxy-a" || got.Proxies[0]["healthy"] != true {
		t.Errorf("list for %q = %s", store.region, body)
	}
	if status, _ := h.do(t, http.MethodGet, "/internal/proxies?region=EU%20West", servicekey.RoleMatchmaker, ""); status != http.StatusBadRequest {
		t.Errorf("a malformed region = %d, want 400", status)
	}
	if status, _ := h.do(t, http.MethodGet, "/internal/proxies", servicekey.RoleProxy, ""); status != http.StatusForbidden {
		t.Errorf("list with the proxy key = %d, want 403", status)
	}

	store.list = nil
	status, body = h.do(t, http.MethodGet, "/internal/proxies", servicekey.RoleMatchmaker, "")
	if status != http.StatusOK || !strings.Contains(body, `"proxies":[]`) {
		t.Errorf("an empty fleet = %d %s, want an empty list", status, body)
	}
}

// TestABoundAllocationNamesItsProxyEverywhere: the descriptor's endpoint, the legacy
// address/port pair and every ticket's prx name the proxy the store bound the allocation
// to, and the re-issue route names it too.
func TestABoundAllocationNamesItsProxyEverywhere(t *testing.T) {
	bound := &transport.ProxyRef{ID: "proxy-b", Address: "proxy-b.play.example.com", Port: 27002, Region: "eu-west"}
	store := &fakeAllocationStore{
		allocate: func(_ context.Context, partyID, _ string, players []string) (pool.Allocation, bool, error) {
			return pool.Allocation{AllocationID: allocID, ServerID: "gs-1", Status: "reserved", Transport: transport.UDP, Proxy: bound}, true, nil
		},
		ticketTarget: func(context.Context, string, string) (string, error) { return "gs-1", nil },
		ticketProxy:  "proxy-b",
	}
	issuer := &fakeIssuer{}
	h := proxyHarness(t, &fakeProxyStore{}, store, issuer)

	status, body := h.do(t, http.MethodPost, allocationsPath, servicekey.RoleSession, allocateBody(allocPartyID, allocPlayerA, allocPlayerB))
	if status != http.StatusCreated {
		t.Fatalf("allocate = %d %s", status, body)
	}
	var resp struct {
		Address    string `json:"address"`
		Port       int    `json:"port"`
		Descriptor struct {
			Region   string `json:"region"`
			Endpoint struct {
				Address string `json:"address"`
				Port    int    `json:"port"`
				ProxyID string `json:"proxy_id"`
			} `json:"endpoint"`
		} `json:"descriptor"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	ep := resp.Descriptor.Endpoint
	if ep.Address != bound.Address || ep.Port != bound.Port || ep.ProxyID != bound.ID || resp.Descriptor.Region != "eu-west" {
		t.Errorf("descriptor = %+v region %q, want proxy-b's endpoint in eu-west", ep, resp.Descriptor.Region)
	}
	if resp.Address != bound.Address || resp.Port != bound.Port {
		t.Errorf("address/port = %s:%d, want proxy-b's", resp.Address, resp.Port)
	}
	if len(issuer.proxies) != 2 || issuer.proxies[0] != "proxy-b" || issuer.proxies[1] != "proxy-b" {
		t.Errorf("tickets named %v, want proxy-b twice", issuer.proxies)
	}

	issuer.proxies = nil
	status, body = h.do(t, http.MethodPost, allocationTicketsPath, servicekey.RoleSession, `{"player_id":"`+allocPlayerA+`"}`)
	if status != http.StatusOK || len(issuer.proxies) != 1 || issuer.proxies[0] != "proxy-b" {
		t.Errorf("re-issue = %d %s naming %v, want proxy-b", status, body, issuer.proxies)
	}
}

// TestAnUnboundAllocationIsDescribedAsBefore: without a bound proxy the endpoint is the
// configured address, with no proxy_id, and tickets carry no prx.
func TestAnUnboundAllocationIsDescribedAsBefore(t *testing.T) {
	store := &fakeAllocationStore{
		allocate: func(context.Context, string, string, []string) (pool.Allocation, bool, error) {
			return pool.Allocation{AllocationID: allocID, ServerID: "gs-1", Status: "reserved", Transport: transport.UDP}, true, nil
		},
	}
	issuer := &fakeIssuer{}
	h := proxyHarness(t, &fakeProxyStore{}, store, issuer)
	status, body := h.do(t, http.MethodPost, allocationsPath, servicekey.RoleSession, allocateBody(allocPartyID, allocPlayerA))
	if status != http.StatusCreated {
		t.Fatalf("allocate = %d %s", status, body)
	}
	if strings.Contains(body, "proxy_id") || !strings.Contains(body, `"endpoint":{"address":"play.example.com","port":27000}`) {
		t.Errorf("descriptor = %s, want the configured endpoint without proxy_id", body)
	}
	if len(issuer.proxies) != 1 || issuer.proxies[0] != "" {
		t.Errorf("tickets named %v, want no proxy", issuer.proxies)
	}
}
