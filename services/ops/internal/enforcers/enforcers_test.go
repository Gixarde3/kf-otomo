package enforcers_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
)

var t0 = time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)

func TestParseRevision(t *testing.T) {
	for in, want := range map[string]int64{`"812"`: 812, `W/"812"`: 812, `"1", "812"`: 1, `*`: 0, ``: 0, `"abc"`: 0, `"-4"`: 0, `"x", "7"`: 7} {
		if got := enforcers.ParseRevision(in); got != want {
			t.Errorf("ParseRevision(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestObserveKeepsLatestPerRoleAndInstance(t *testing.T) {
	tr := enforcers.New()
	tr.Observe(servicekey.RoleGateway, "gw-1", `"10"`, t0)
	tr.Observe(servicekey.RoleGateway, "gw-2", `"9"`, t0)
	tr.Observe(servicekey.RoleGateway, "gw-1", `"11"`, t0.Add(5*time.Second))
	tr.Observe(servicekey.RoleAuth, "", ``, t0)
	got := tr.Entries(t0.Add(6 * time.Second))
	if len(got) != 3 || got[0].Role != servicekey.RoleAuth || got[0].HeldRevision != 0 ||
		got[1].Instance != "gw-1" || got[1].HeldRevision != 11 || got[2].Instance != "gw-2" {
		t.Fatalf("%+v", got)
	}
}

func TestInstanceIsCleanedAndBounded(t *testing.T) {
	tr := enforcers.New()
	tr.Observe(servicekey.RoleAuth, " ho st\r\n\x00"+strings.Repeat("a", 200), `"1"`, t0)
	e := tr.Entries(t0)[0]
	if len(e.Instance) != enforcers.MaxInstance || e.Instance[:4] != "host" {
		t.Fatalf("%q", e.Instance)
	}
}

func TestMapIsBoundedAndEvictsOldest(t *testing.T) {
	tr := enforcers.New()
	for i := 0; i < enforcers.MaxEntries+10; i++ {
		tr.Observe(servicekey.RoleGateway, fmt.Sprintf("i%03d", i), `"1"`, t0.Add(time.Duration(i)*time.Second))
	}
	got := tr.Entries(t0.Add(100 * time.Second))
	if len(got) != enforcers.MaxEntries {
		t.Fatalf("%d entries", len(got))
	}
	for _, e := range got {
		if e.Instance < "i010" {
			t.Fatalf("the oldest survived: %s", e.Instance)
		}
	}
}

func TestStaleEntriesArePruned(t *testing.T) {
	tr := enforcers.New()
	tr.Observe(servicekey.RoleSession, "s", `"1"`, t0)
	if len(tr.Entries(t0.Add(enforcers.Retention))) != 1 {
		t.Fatal("pruned too early")
	}
	if len(tr.Entries(t0.Add(enforcers.Retention+time.Second))) != 0 {
		t.Fatal("not pruned")
	}
}

func TestApplied(t *testing.T) {
	now := t0.Add(10 * time.Second)
	e := func(rev int64, age time.Duration) enforcers.Entry {
		return enforcers.Entry{Role: servicekey.RoleGateway, HeldRevision: rev, LastSeen: now.Add(-age)}
	}
	cases := []struct {
		name    string
		entries []enforcers.Entry
		want    bool
		reason  string
	}{
		{"none seen", nil, false, enforcers.ReasonNoneSeen},
		{"only stale seen", []enforcers.Entry{e(5, 91*time.Second)}, false, enforcers.ReasonNoneSeen},
		{"behind", []enforcers.Entry{e(4, time.Second), e(5, time.Second)}, false, enforcers.ReasonBehind},
		{"unknown revision", []enforcers.Entry{e(0, time.Second)}, false, enforcers.ReasonBehind},
		{"equal", []enforcers.Entry{e(5, time.Second)}, true, enforcers.ReasonApplied},
		// An enforcer above the snapshot refuses it as older, so the snapshot is not in force
		// there, and that outranks another enforcer merely being behind.
		{"ahead", []enforcers.Entry{e(6, time.Second)}, false, enforcers.ReasonAhead},
		{"ahead and behind", []enforcers.Entry{e(4, time.Second), e(6, time.Second)}, false, enforcers.ReasonAhead},
		{"a stale enforcer ahead does not count", []enforcers.Entry{e(5, time.Second), e(9, 2*time.Minute)}, true, enforcers.ReasonApplied},
		{"a stale straggler does not hold it back", []enforcers.Entry{e(5, time.Second), e(1, 2*time.Minute)}, true, enforcers.ReasonApplied},
		{"boundary", []enforcers.Entry{e(5, enforcers.FreshWindow)}, true, enforcers.ReasonApplied},
	}
	for _, c := range cases {
		if got, reason := enforcers.Applied(c.entries, 5, now); got != c.want || reason != c.reason {
			t.Errorf("%s: %v %s", c.name, got, reason)
		}
	}
}

func TestAhead(t *testing.T) {
	now := t0.Add(10 * time.Second)
	cases := []struct {
		name string
		held int64
		age  time.Duration
		want bool
	}{
		{"above", 49, time.Second, true},
		{"equal", 48, time.Second, false},
		{"below", 47, time.Second, false},
		{"above but silent", 49, enforcers.FreshWindow + time.Second, false},
	}
	for _, c := range cases {
		e := enforcers.Entry{Role: servicekey.RoleGateway, HeldRevision: c.held, LastSeen: now.Add(-c.age)}
		if got := enforcers.Ahead(e, 48, now); got != c.want {
			t.Errorf("%s: Ahead = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNilTrackerIsInert(t *testing.T) {
	var tr *enforcers.Tracker
	tr.Observe(servicekey.RoleAuth, "x", `"1"`, t0)
	if tr.Entries(t0) != nil {
		t.Fatal("nil tracker reported entries")
	}
}

func TestConcurrentUse(t *testing.T) {
	tr := enforcers.New()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				tr.Observe(servicekey.RoleGateway, fmt.Sprintf("g%d-%d", g, i%100), `"3"`, t0.Add(time.Duration(i)*time.Second))
				tr.Entries(t0.Add(time.Duration(i) * time.Second))
			}
		}(g)
	}
	wg.Wait()
	if n := len(tr.Entries(t0.Add(200 * time.Second))); n > enforcers.MaxEntries {
		t.Fatalf("%d", n)
	}
}
