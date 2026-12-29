package allocation

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// regionFake is one region's Allocator: it holds matches by id and records what it was asked.
type regionFake struct {
	mu      sync.Mutex
	region  string
	held    map[string]string // match id -> allocation id
	calls   []string
	regions []string // the region field of each reservation body
}

func (f *regionFake) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/matches":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			region, _ := body["region"].(string)
			f.regions = append(f.regions, region)
			id := body["match_id"].(string)
			alloc := "a-" + f.region + "-" + id
			f.held[id] = alloc
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"allocation_id": alloc, "match_id": id, "status": "reserved",
				"descriptor": map[string]any{"transport": "otomo-udp", "region": f.region}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/internal/matches/"):
			id := strings.TrimPrefix(r.URL.Path, "/internal/matches/")
			alloc, ok := f.held[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"no"}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"allocation_id": alloc, "status": "reserved"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tickets"):
			_ = json.NewEncoder(w).Encode(map[string]any{"allocation_id": "x", "ticket": "ticket-" + f.region, "expires_at": time.Now().Add(time.Minute)})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func newRegionFake(region string) *regionFake {
	return &regionFake{region: region, held: map[string]string{}}
}

func TestRouterRoutesEachCallToItsRegion(t *testing.T) {
	eu, us := newRegionFake("eu-west"), newRegionFake("us-east")
	local := httptest.NewServer(eu.handler())
	defer local.Close()
	// The fleet's relay: /internal/regions/us-east/allocator/<route> reaches us-east.
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, "/internal/regions/us-east/allocator")
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		r.URL.Path = rest
		us.handler().ServeHTTP(w, r)
	}))
	defer fleet.Close()

	matchRegion := map[string]string{}
	router := NewRouter(New(local.URL, "k", time.Second), "eu-west", fleet.URL, "k", time.Second)
	router.Remote = func(r string) bool { return r == "us-east" }
	router.Remotes = func() []string { return []string{"us-east"} }
	router.RegionOf = func(_ context.Context, id string) (string, bool, error) {
		r, ok := matchRegion[id]
		return r, ok, nil
	}
	ctx := context.Background()

	resEU, err := router.Reserve(ctx, Request{MatchID: "m-eu", PlayerCount: 2, Region: "eu-west"})
	if err != nil || resEU.Descriptor.Region != "eu-west" {
		t.Fatalf("eu reserve: %+v %v", resEU, err)
	}
	resUS, err := router.Reserve(ctx, Request{MatchID: "m-us", PlayerCount: 2, Region: "us-east"})
	if err != nil || resUS.Descriptor.Region != "us-east" {
		t.Fatalf("us reserve: %+v %v", resUS, err)
	}
	// The local region is asked without a region, a remote one with its own.
	if eu.regions[0] != "" || us.regions[0] != "us-east" {
		t.Fatalf("reservation regions: eu %q, us %q", eu.regions, us.regions)
	}
	// An unknown region is the local one.
	if _, err := router.Reserve(ctx, Request{MatchID: "m-x", PlayerCount: 2, Region: "nowhere"}); err != nil || len(eu.regions) != 2 {
		t.Fatalf("unknown region: %v, eu saw %d", err, len(eu.regions))
	}

	// Calls about a match go to its recorded region.
	matchRegion["m-us"] = "us-east"
	if tk, err := router.Ticket(ctx, "m-us", "p"); err != nil || tk.Value != "ticket-us-east" {
		t.Fatalf("ticket %+v %v", tk, err)
	}
	if tk, err := router.Ticket(ctx, "m-unrecorded", "p"); err != nil || tk.Value != "ticket-eu-west" {
		t.Fatalf("an unrecorded match's ticket %+v %v (want the local region's)", tk, err)
	}
	// A match nobody recorded (a formation that never wrote it) is found in whichever region holds it.
	held, err := NewRouterLike(router).Match(ctx, "m-us")
	if err != nil || held.AllocationID != resUS.AllocationID {
		t.Fatalf("fan-out read %+v %v", held, err)
	}
	if _, err := router.Match(ctx, "m-never"); err == nil || !strings.Contains(err.Error(), "never held") {
		t.Fatalf("a match no region held: %v", err)
	}

	// A release goes to the region that reserved it.
	us.calls, eu.calls = nil, nil
	if err := router.Release(ctx, resUS.AllocationID); err != nil {
		t.Fatal(err)
	}
	if len(us.calls) != 1 || len(eu.calls) != 0 {
		t.Fatalf("release went to eu %v / us %v", eu.calls, us.calls)
	}
	// One it never saw is released everywhere.
	us.calls, eu.calls = nil, nil
	if err := router.Release(ctx, "a-unknown"); err != nil {
		t.Fatal(err)
	}
	if len(us.calls) != 1 || len(eu.calls) != 1 {
		t.Fatalf("unknown release went to eu %v / us %v", eu.calls, us.calls)
	}
}

// NewRouterLike is a router with the same regions and no record of any match, as the repair
// pass sees a formation that never wrote its match.
func NewRouterLike(r *Router) *Router {
	c := NewRouter(r.local, r.localRegion, r.fleetURL, r.key, r.timeout)
	c.Remote, c.Remotes = r.Remote, r.Remotes
	c.RegionOf = func(context.Context, string) (string, bool, error) { return "", false, nil }
	return c
}
