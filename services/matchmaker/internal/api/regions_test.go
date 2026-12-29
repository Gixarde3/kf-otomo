package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/regions"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

// fleetCatalog is a region catalogue spanning eu-west (local) and us-east.
func fleetCatalog(t *testing.T) *regions.Catalog {
	c := regions.NewCatalog(regions.CatalogConfig{Local: "eu-west", FleetURL: "http://fleet.invalid",
		LocalProxies: func(context.Context) ([]allocation.Proxy, error) {
			return []allocation.Proxy{{ProxyID: "proxy-a", Address: "203.0.113.7", Port: 27000, MaxSessions: 10, Healthy: true}}, nil
		}})
	_ = c.Refresh(context.Background()) // the fleet half fails; the local proxies load
	c.SetRemote(map[string][]allocation.Proxy{"us-east": {{ProxyID: "proxy-u", Address: "198.51.100.9", Port: 27001, MaxSessions: 10, Healthy: true}}})
	return c
}

func TestRegionsRouteListsProbeTargets(t *testing.T) {
	h := MatchRegions(PlayerDeps{Regions: fleetCatalog(t)})
	status, body, raw := playerCall(t, h, http.MethodGet, PlayerRegionsPath, "", uuid.New().String())
	if status != http.StatusOK || body["default_region"] != "eu-west" || body["max_age_seconds"] != float64(300) {
		t.Fatalf("%d %s", status, raw)
	}
	if !strings.Contains(raw, `{"region":"eu-west","targets":[{"address":"203.0.113.7","port":27000,"proxy_id":"proxy-a"}]}`) ||
		!strings.Contains(raw, `{"region":"us-east","targets":[{"address":"198.51.100.9","port":27001,"proxy_id":"proxy-u"}]}`) {
		t.Fatalf("targets %s", raw)
	}
}

// TestEnqueueRecordsThePartysWorstMemberLatency: the leader sends theirs with the enqueue, the
// other member reported earlier, and the entry records the worst of the two per region,
// keeping only regions both reported and this deployment knows.
func TestEnqueueRecordsThePartysWorstMemberLatency(t *testing.T) {
	q := newPlayerQueue(t)
	vk, prefix := testdb.Valkey(t)
	lat := store.NewLatencies(vk, prefix)
	leader := uuid.New().String()
	roster := partyOf(leader)
	d := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, Regions: fleetCatalog(t), Latencies: lat}

	member := roster.Players[1]
	status, _, raw := playerCall(t, ReportLatencies(d), http.MethodPut, PlayerLatenciesPath,
		`{"latencies":{"eu-west":40,"us-east":95,"ap-southeast":20}}`, member)
	if status != http.StatusNoContent {
		t.Fatalf("report: %d %s", status, raw)
	}
	body := strings.TrimSuffix(laneBody(), "}") + `,"latencies":{"eu-west":20,"us-east":120,"sa-east":5}}`
	status, _, raw = playerCall(t, Enqueue(d), http.MethodPost, matchURL(roster.PartyID), body, leader)
	if status != http.StatusCreated {
		t.Fatalf("enqueue: %d %s", status, raw)
	}
	e, err := q.DB.LiveEntry(context.Background(), roster.PartyID)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.RegionLatency) != 2 || e.RegionLatency["eu-west"] != 40 || e.RegionLatency["us-east"] != 120 {
		t.Fatalf("entry latency %v, want eu-west 40 and us-east 120", e.RegionLatency)
	}

	// A party whose other member never reported plays in the default region: no figures.
	leader2 := uuid.New().String()
	roster2 := partyOf(leader2)
	d.Roster = fakeRoster{roster2.PartyID: roster2}
	body = strings.TrimSuffix(laneBody(), "}") + `,"latencies":{"eu-west":20}}`
	if status, _, raw := playerCall(t, Enqueue(d), http.MethodPost, matchURL(roster2.PartyID), body, leader2); status != http.StatusCreated {
		t.Fatalf("enqueue: %d %s", status, raw)
	}
	if e, _ := q.DB.LiveEntry(context.Background(), roster2.PartyID); e.RegionLatency != nil {
		t.Fatalf("entry latency %v, want none", e.RegionLatency)
	}
}

func TestLatencyReportsAreValidated(t *testing.T) {
	d := PlayerDeps{Regions: fleetCatalog(t)}
	for _, body := range []string{
		`{"latencies":{"EU":10}}`,
		`{"latencies":{"eu-west":-1}}`,
		`{"latencies":{"eu-west":10001}}`,
		`{"latency":{"eu-west":10}}`,
	} {
		if status, _, raw := playerCall(t, ReportLatencies(d), http.MethodPut, PlayerLatenciesPath, body, uuid.New().String()); status != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, status, raw)
		}
	}
	// A single-region deployment accepts a report and keeps nothing.
	single := regions.NewCatalog(regions.CatalogConfig{Local: "default"})
	if status, _, raw := playerCall(t, ReportLatencies(PlayerDeps{Regions: single}), http.MethodPut, PlayerLatenciesPath,
		`{"latencies":{"default":12}}`, uuid.New().String()); status != http.StatusNoContent {
		t.Fatalf("single region: %d %s", status, raw)
	}
}
