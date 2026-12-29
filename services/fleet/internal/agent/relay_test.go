package agent_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/agent"
	"github.com/otomo-live/otomo/services/fleet/internal/link"
	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// The relay (design/43 §6) end to end over loopback mutual TLS: the control plane's
// internal relay routes, the link listener, and one agent per region relaying to a
// stand-in Allocator and taking its callbacks.

// relayEnv is a control plane with the relay wired: its link, its internal listener and
// a recorder standing in for the Matchmaker the callbacks reach.
type relayEnv struct {
	t        *testing.T
	ca       *pki.CA
	st       *store.Mem
	link     *link.Server
	linkURL  string
	internal string // base URL of the internal relay routes

	mu        sync.Mutex
	callbacks []recorded
}

type recorded struct {
	path, auth, region string
}

func newRelayEnv(t *testing.T, regions ...string) *relayEnv {
	t.Helper()
	ca, err := pki.NewEphemeralCA("test CA", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e := &relayEnv{t: t, ca: ca, st: store.NewMem()}
	mm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.callbacks = append(e.callbacks, recorded{path: r.URL.Path, auth: r.Header.Get("Authorization"), region: r.Header.Get("X-Otomo-Region")})
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"recorded":true}`)
	}))
	t.Cleanup(mm.Close)
	srv, err := link.New(link.Config{
		Jurisdiction: jurisdiction, Hosts: []string{"127.0.0.1"}, CertLifetime: pki.DefaultClientLifetime,
		PlayerJWKSFile: filepath.Join(t.TempDir(), "none.json"), Log: quiet(),
		Callbacks: map[string]string{"matchmaker": mm.URL}, LocalRegion: "default",
	}, ca, e.st)
	if err != nil {
		t.Fatal(err)
	}
	e.link = srv
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv.Handler(), TLSConfig: srv.TLSConfig(), ErrorLog: slog.NewLogLogger(quiet().Handler(), slog.LevelError)}
	go func() { _ = hs.Serve(tls.NewListener(ln, hs.TLSConfig)) }()
	t.Cleanup(func() { _ = hs.Close() })
	e.linkURL = "https://" + ln.Addr().String()

	mux := http.NewServeMux()
	for p, h := range srv.InternalHandlers() {
		mux.Handle(p, h)
	}
	internal := httptest.NewServer(mux)
	t.Cleanup(internal.Close)
	e.internal = internal.URL

	for _, r := range regions {
		if err := e.st.CreateRegion(context.Background(), store.Region{ID: r, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// startAgent enrols a node of region relaying to allocatorURL, starts its relay and its
// callback listener, and returns the agent and the callback listener's base URL.
func (e *relayEnv) startAgent(ctx context.Context, region, allocatorURL, allocatorKey string) (*agent.Agent, string) {
	e.t.Helper()
	tok, err := token.New(jurisdiction, region, e.ca.Pin(), e.linkURL)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.st.CreateToken(ctx, store.Token{ID: tok.ID, Region: region, SecretHash: token.SecretHash(tok.Secret),
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		e.t.Fatal(err)
	}
	a, err := agent.New(ctx, agent.Config{
		Token: tok.Encode(), Node: "node-1", StateDir: e.t.TempDir(), Version: "v1.4.0", Log: quiet(),
		Timeout: 5 * time.Second, AllocatorURL: allocatorURL, AllocatorKey: allocatorKey,
	})
	if err != nil {
		e.t.Fatalf("enrol %s: %v", region, err)
	}
	go func() { _ = a.RunRelay(ctx) }()
	cb := httptest.NewServer(a.CallbackHandler())
	e.t.Cleanup(cb.Close)
	waitFor(e.t, func() bool { return relayConnected(e, region) })
	return a, cb.URL
}

func relayConnected(e *relayEnv, region string) bool {
	var view link.RegionsView
	getJSON(e.t, e.internal+"/internal/regions", &view)
	for _, r := range view.Regions {
		if r.Region == region {
			return r.Relay
		}
	}
	return false
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in 5 s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func getJSON(t *testing.T, url string, v any) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("GET %s: %d %s", url, res.StatusCode, raw)
	}
	if err := json.NewDecoder(res.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

func call(t *testing.T, method, url, auth, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

// fakeAllocator answers like an Allocator of one region: it echoes what it was asked,
// with the key it was asked with, and lists one proxy.
func fakeAllocator(t *testing.T, region string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/internal/proxies" {
			_ = json.NewEncoder(w).Encode(map[string]any{"proxies": []map[string]any{{
				"proxy_id": "proxy-" + region, "region": region, "address": "203.0.113.7", "port": 27000,
				"sessions": 3, "assigned": 1, "max_sessions": 100, "healthy": true,
			}}})
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"region": region, "method": r.Method, "path": r.URL.RequestURI(), "auth": r.Header.Get("Authorization"), "body": string(body),
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRelayCarriesCallsToEachRegionsAllocatorAndCallbacksBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := newRelayEnv(t, "eu-west", "us-east", "ap-southeast")
	euAlloc, usAlloc := fakeAllocator(t, "eu-west"), fakeAllocator(t, "us-east")
	euAgent, euCallbacks := e.startAgent(ctx, "eu-west", euAlloc.URL, "mm-key")
	e.startAgent(ctx, "us-east", usAlloc.URL, "mm-key")

	// A call reaches the named region's Allocator, with the caller's key, body and query.
	for _, region := range []string{"eu-west", "us-east"} {
		status, raw := call(t, http.MethodPost, e.internal+"/internal/regions/"+region+"/allocator/internal/matches",
			"Bearer mm-key", `{"match_id":"m-1"}`)
		var got map[string]string
		_ = json.Unmarshal([]byte(raw), &got)
		if status != http.StatusCreated || got["region"] != region || got["path"] != "/internal/matches" ||
			got["auth"] != "Bearer mm-key" || got["body"] != `{"match_id":"m-1"}` || got["method"] != http.MethodPost {
			t.Fatalf("%s: %d %s", region, status, raw)
		}
	}
	status, raw := call(t, http.MethodGet, e.internal+"/internal/regions/eu-west/allocator/internal/matches/abc-1", "Bearer k", "")
	if status != http.StatusCreated || !strings.Contains(raw, `"path":"/internal/matches/abc-1"`) {
		t.Fatalf("GET relayed: %d %s", status, raw)
	}

	// Concurrent calls each get their own answer.
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := "c" + strings.Repeat("x", i)
			status, raw := call(t, http.MethodPost, e.internal+"/internal/regions/us-east/allocator/internal/matches/"+id+"/tickets", "Bearer k", "")
			if status != http.StatusCreated || !strings.Contains(raw, "/internal/matches/"+id+"/tickets") {
				t.Errorf("concurrent call %d: %d %s", i, status, raw)
			}
		}()
	}
	wg.Wait()

	// Not allow-listed: refused by the control plane before it reaches any region.
	for _, path := range []string{"/internal/servers/register", "/internal/matches/../servers", "/internal/allocations"} {
		if status, raw := call(t, http.MethodPost, e.internal+"/internal/regions/eu-west/allocator"+path, "Bearer k", ""); status != http.StatusForbidden && status != http.StatusNotFound {
			t.Fatalf("%s relayed: %d %s", path, status, raw)
		}
	}
	// A region with no agent is unreachable at once; so is one that does not exist.
	for _, region := range []string{"ap-southeast", "nowhere"} {
		start := time.Now()
		status, raw := call(t, http.MethodPost, e.internal+"/internal/regions/"+region+"/allocator/internal/matches", "Bearer k", "{}")
		if status != http.StatusServiceUnavailable || !strings.Contains(raw, "region_unreachable") || time.Since(start) > time.Second {
			t.Fatalf("%s: %d %s after %s", region, status, raw, time.Since(start))
		}
	}

	// A callback from eu-west's Allocator reaches the Matchmaker with the Allocator's key and
	// the region the certificate proved; one that is not allow-listed does not.
	status, raw = call(t, http.MethodPost, euCallbacks+"/relay/matchmaker/internal/matchmaker/matches/m-1/ended", "Bearer cb-key", `{"reason":"ended"}`)
	if status != http.StatusOK || !strings.Contains(raw, "recorded") {
		t.Fatalf("callback: %d %s", status, raw)
	}
	if status, _ := call(t, http.MethodPost, euCallbacks+"/relay/matchmaker/internal/matchmaker/queue", "Bearer cb-key", ""); status != http.StatusForbidden {
		t.Fatalf("a callback off the allow-list answered %d", status)
	}
	if status, _ := call(t, http.MethodPost, euCallbacks+"/relay/economy/internal/economy/loot", "Bearer cb-key", ""); status != http.StatusForbidden {
		t.Fatalf("a callback to an unknown target answered %d", status)
	}
	e.mu.Lock()
	got := append([]recorded(nil), e.callbacks...)
	e.mu.Unlock()
	if len(got) != 1 || got[0] != (recorded{path: "/internal/matchmaker/matches/m-1/ended", auth: "Bearer cb-key", region: "eu-west"}) {
		t.Fatalf("callbacks %+v", got)
	}

	// The heartbeat carries the region's proxies, and the region list serves them.
	if err := euAgent.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	var view link.RegionsView
	getJSON(t, e.internal+"/internal/regions", &view)
	if view.LocalRegion != "default" || len(view.Regions) != 3 {
		t.Fatalf("regions %+v", view)
	}
	for _, r := range view.Regions {
		switch r.Region {
		case "eu-west":
			if !r.Online || !r.Relay || len(r.Proxies) != 1 || r.Proxies[0].ProxyID != "proxy-eu-west" || r.Proxies[0].Port != 27000 {
				t.Fatalf("eu-west %+v", r)
			}
		case "us-east":
			if r.Online || !r.Relay {
				t.Fatalf("us-east (relaying, no heartbeat yet) %+v", r)
			}
		case "ap-southeast":
			if r.Online || r.Relay {
				t.Fatalf("ap-southeast (no agent) %+v", r)
			}
		}
	}
}

// TestARegionCannotAnswerAnotherRegionsCall: an answer is matched to the region whose
// certificate took the call, so one region's agent cannot answer for another.
func TestARegionCannotAnswerAnotherRegionsCall(t *testing.T) {
	hub := link.NewHub(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan []link.RelayRequest, 1)
	go func() { got <- hub.Poll(ctx, "eu-west", time.Second) }()
	waitFor(t, func() bool { return hub.Connected("eu-west") })
	answered := make(chan link.RelayResponse, 1)
	go func() {
		resp, _ := hub.Do(ctx, "eu-west", link.RelayRequest{Method: http.MethodGet, Path: "/internal/proxies?region=eu-west"})
		answered <- resp
	}()
	reqs := <-got
	if len(reqs) != 1 || reqs[0].Path != "/internal/proxies?region=eu-west" {
		t.Fatalf("polled %+v", reqs)
	}
	if hub.Respond("us-east", link.RelayResponse{ID: reqs[0].ID, Status: 200}) {
		t.Fatal("another region answered the call")
	}
	if !hub.Respond("eu-west", link.RelayResponse{ID: reqs[0].ID, Status: 204}) {
		t.Fatal("the region's own answer was refused")
	}
	if resp := <-answered; resp.Status != 204 {
		t.Fatalf("answer %+v", resp)
	}
}

func TestAllowed(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodPost, "/internal/matches", true},
		{http.MethodGet, "/internal/proxies?region=eu-west", true},
		{http.MethodDelete, "/internal/allocations/0b1c-2d", true},
		{http.MethodGet, "/internal/matches", false},
		{http.MethodPost, "/internal/matches/", false},
		{http.MethodPost, "/internal/matches/a/../b/tickets", false},
		{http.MethodPost, "/internal/matches/%2e%2e/tickets", false},
		{http.MethodPost, "/internal/servers/register", false},
		{http.MethodPost, "internal/matches", false},
	} {
		if got := link.Allowed(link.AllocatorRoutes, tc.method, tc.path); got != tc.want {
			t.Errorf("%s %s: %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}
