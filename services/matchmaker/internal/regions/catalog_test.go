package regions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
)

func TestCatalogWithoutTheFleetIsNotRegionAware(t *testing.T) {
	c := NewCatalog(CatalogConfig{Local: "default", LocalProxies: func(context.Context) ([]allocation.Proxy, error) {
		return []allocation.Proxy{{ProxyID: "p", Address: "203.0.113.1", Port: 27000, MaxSessions: 5, Healthy: true}}, nil
	}})
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := c.Policy(); p.Regional() || p.Default != "default" {
		t.Fatalf("policy %+v", p)
	}
	if got := c.Targets(); len(got) != 1 || got[0].Region != "default" || len(got[0].Targets) != 1 {
		t.Fatalf("targets %+v", got)
	}
}

func TestCatalogPolicyFollowsTheFleetAndCapacity(t *testing.T) {
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"local_region":"eu-west","regions":[
			{"region":"us-east","online":true,"relay":true,"proxies":[{"proxy_id":"u1","address":"198.51.100.1","port":27000,"max_sessions":10,"sessions":10,"healthy":true},
			                                                          {"proxy_id":"u2","address":"198.51.100.2","port":27000,"max_sessions":10,"sessions":1,"healthy":true}]},
			{"region":"ap-southeast","online":true,"relay":true,"proxies":[{"proxy_id":"a1","address":"192.0.2.1","port":27000,"max_sessions":10,"sessions":10,"healthy":true}]},
			{"region":"sa-east","online":false,"relay":false,"proxies":[]},
			{"region":"eu-north","online":true,"relay":false,"proxies":[]}]}`))
	}))
	defer fleet.Close()
	now := time.Unix(1_800_000_000, 0)
	c := NewCatalog(CatalogConfig{Local: "eu-west", FleetURL: fleet.URL, Now: func() time.Time { return now },
		LocalProxies: func(context.Context) ([]allocation.Proxy, error) { return nil, nil }})
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	// ap-southeast's only proxy is full; sa-east is offline; eu-north's agent is not relaying.
	if p := c.Policy(); !slices.Equal(p.Placeable, []string{"eu-west", "us-east"}) {
		t.Fatalf("placeable %v", p.Placeable)
	}
	if !c.Remote("sa-east") || c.Remote("eu-west") || !c.Known("eu-west") || c.Known("mars") {
		t.Fatal("Remote/Known")
	}
	// A failed placement leaves the region out for a while.
	c.Unplaceable("us-east")
	if p := c.Policy(); !slices.Equal(p.Placeable, []string{"eu-west"}) {
		t.Fatalf("after a failure: %v", p.Placeable)
	}
	now = now.Add(fullFor)
	if p := c.Policy(); !slices.Equal(p.Placeable, []string{"eu-west", "us-east"}) {
		t.Fatalf("after the cool-down: %v", p.Placeable)
	}
	// Probe targets: proxies with room, connected regions only.
	targets := map[string][]Target{}
	for _, rt := range c.Targets() {
		targets[rt.Region] = rt.Targets
	}
	if len(targets["us-east"]) != 1 || targets["us-east"][0].ProxyID != "u2" || len(targets["ap-southeast"]) != 0 {
		t.Fatalf("targets %+v", targets)
	}
	if _, listed := targets["sa-east"]; listed {
		t.Fatal("an offline region is listed for probing")
	}
}
