package api

import (
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/store"
)

var now = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func opts() ViewOptions {
	return ViewOptions{Jurisdiction: "core", LocalRegion: "default", Version: "v1.4.0", Stale: 45 * time.Second, Offline: 5 * time.Minute, Now: now}
}

func codes(ws []Warning) map[string]string {
	out := map[string]string{}
	for _, w := range ws {
		out[w.Code] = w.Severity
	}
	return out
}

func TestDrift(t *testing.T) {
	cases := []struct {
		control, got, code, severity string
	}{
		{"v1.4.0", "v1.4.0", "", ""},
		{"v1.4.0", "", "", ""},
		{"v1.4.0", "v1.4.1", "version_ahead", SeverityWarn},
		{"v1.4.2", "v1.4.0", "version_drift", SeverityWarn},
		{"v1.4.0", "v1.3.9", "version_drift", SeverityWarn},
		{"v1.4.0", "v1.2.0", "version_behind", SeverityError},
		{"v2.0.0", "v1.9.0", "version_major", SeverityError},
		{"v1.4.0", "v2.0.0", "version_major", SeverityError},
		{"v1.4.0", "4f2a9c1", "version_drift", SeverityWarn},
		{"dev", "dev", "", ""},
		{"1.4.0", "v1.4.0-rc1", "version_drift", SeverityWarn},
	}
	for _, c := range cases {
		w := Drift(c.control, c.got, "x")
		switch {
		case c.code == "" && w != nil:
			t.Errorf("Drift(%s, %s) = %+v, want none", c.control, c.got, w)
		case c.code != "" && (w == nil || w.Code != c.code || w.Severity != c.severity):
			t.Errorf("Drift(%s, %s) = %+v, want %s/%s", c.control, c.got, w, c.code, c.severity)
		}
	}
}

func TestNodeStatusByHeartbeatAge(t *testing.T) {
	regions := []store.Region{{ID: "west-1", CreatedAt: now}}
	for _, c := range []struct {
		age    time.Duration
		status string
	}{
		{10 * time.Second, "online"}, {45 * time.Second, "online"}, {time.Minute, "stale"}, {6 * time.Minute, "offline"},
	} {
		v := BuildView(regions, []store.Node{{Region: "west-1", Node: "n", Version: "v1.4.0", Health: "ok", ReceivedAt: now.Add(-c.age)}}, opts())
		if got := v.Regions[0].Nodes[0].Status; got != c.status {
			t.Errorf("age %s: status %s, want %s", c.age, got, c.status)
		}
	}
	v := BuildView(regions, []store.Node{{Region: "west-1", Node: "n", Health: "ok", ReceivedAt: now.Add(-time.Hour)}}, opts())
	if codes(v.Regions[0].Warnings)["region_offline"] != SeverityError {
		t.Fatalf("a region with no online node: %+v", v.Regions[0].Warnings)
	}
}

func TestNodeWarnings(t *testing.T) {
	n := store.Node{
		Region: "west-1", Node: "n", Version: "v1.4.0", Health: "degraded", ReceivedAt: now,
		ClockSkew: 3 * time.Minute, CertNotAfter: now.Add(2 * time.Hour),
		Services: []store.ServiceStatus{{Name: "allocator", Version: "v1.2.0", Healthy: true}},
	}
	v := BuildView([]store.Region{{ID: "west-1", CreatedAt: now}}, []store.Node{n}, opts())
	got := codes(v.Regions[0].Nodes[0].Warnings)
	want := map[string]string{"unhealthy": SeverityWarn, "clock_skew": SeverityWarn, "cert_expiring": SeverityWarn, "version_behind": SeverityError}
	for c, s := range want {
		if got[c] != s {
			t.Errorf("warning %s = %q, want %q (all: %v)", c, got[c], s, got)
		}
	}
	if v.Summary.Warnings != len(want) {
		t.Errorf("summary counts %d warnings, want %d", v.Summary.Warnings, len(want))
	}

	n.CertNotAfter, n.Health, n.ClockSkew = now.Add(-time.Minute), "down", 0
	n.Services = nil
	got = codes(BuildView([]store.Region{{ID: "west-1"}}, []store.Node{n}, opts()).Regions[0].Nodes[0].Warnings)
	if got["cert_expired"] != SeverityError || got["unhealthy"] != SeverityError {
		t.Fatalf("expired and down: %v", got)
	}
}

func TestRevokedNodeShowsOnlyThat(t *testing.T) {
	at := now
	n := store.Node{Region: "west-1", Node: "n", Version: "v0.1.0", Health: "down", ReceivedAt: now.Add(-time.Hour), RevokedAt: &at}
	nv := BuildView([]store.Region{{ID: "west-1"}}, []store.Node{n}, opts()).Regions[0].Nodes[0]
	if nv.Status != "revoked" || len(nv.Warnings) != 0 {
		t.Fatalf("revoked node %+v", nv)
	}
}

func TestRegionStatesAndSummary(t *testing.T) {
	removed := now
	regions := []store.Region{
		{ID: "a", CreatedAt: now},
		{ID: "b", CreatedAt: now},
		{ID: "c", CreatedAt: now, RemovedAt: &removed},
	}
	nodes := []store.Node{{Region: "b", Node: "n1", Health: "ok", Version: "v1.4.0", ReceivedAt: now}, {Region: "b", Node: "n2", Health: "ok", Version: "v1.4.0", ReceivedAt: now}}
	v := BuildView(regions, nodes, opts())
	states := map[string]string{}
	for _, r := range v.Regions {
		states[r.ID] = r.State
	}
	if states["a"] != "pending" || states["b"] != "active" || states["c"] != "removed" {
		t.Fatalf("states %v", states)
	}
	if v.Summary.Regions != 2 || v.Summary.Nodes != 2 || v.Summary.Online != 2 {
		t.Fatalf("summary %+v", v.Summary)
	}
	if v.Jurisdiction.Label != "core" || v.ControlPlane.LocalRegion != "default" {
		t.Fatalf("header %+v %+v", v.Jurisdiction, v.ControlPlane)
	}
}

func TestEmptyFleetIsAnEmptyListNotNull(t *testing.T) {
	v := BuildView(nil, nil, opts())
	if v.Regions == nil {
		t.Fatal("regions is nil; the UI expects []")
	}
}
