package regions

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// A deterministic simulation of region-aware matchmaking: fake regions, players with a
// latency to each, a clock that ticks one second at a time, and formation run on every
// tick the way the worker runs it (as many matches as the queue supplies). It checks where
// matches are placed, that the search widens only after the wait and only within the
// latency limit, and that a far-away player is not starved by a stream of nearby ones.

var simRegions = []string{"eu-west", "us-east", "ap-southeast"}

type simParty struct {
	name     string
	size     int
	latency  map[string]int // worst-member
	arrived  int            // tick
	matched  int            // tick, -1 while queued
	region   string
	together []string
}

type sim struct {
	t       *testing.T
	policy  Policy
	size    int
	tick    int
	queue   []*simParty
	done    []*simParty
	matches [][]*simParty
}

func newSim(t *testing.T, size int, p Policy) *sim {
	return &sim{t: t, policy: p, size: size}
}

func (s *sim) arrive(name string, size int, latency map[string]int) *simParty {
	p := &simParty{name: name, size: size, latency: latency, arrived: s.tick, matched: -1}
	s.queue = append(s.queue, p)
	return p
}

// step forms every match the queue can supply at this tick, then advances the clock.
func (s *sim) step() {
	for {
		cands := make([]Candidate, len(s.queue))
		for i, p := range s.queue {
			cands[i] = Candidate{Size: p.size, Waited: time.Duration(s.tick-p.arrived) * time.Second, Latency: p.latency}
		}
		region, picked := Plan(cands, s.size, s.policy)
		if picked == nil {
			break
		}
		var match []*simParty
		for _, i := range picked {
			p := s.queue[i]
			p.matched, p.region = s.tick, region
			match = append(match, p)
		}
		for _, p := range match {
			for _, q := range match {
				if q != p {
					p.together = append(p.together, q.name)
				}
			}
		}
		s.matches = append(s.matches, match)
		s.done = append(s.done, match...)
		s.queue = slices.DeleteFunc(s.queue, func(p *simParty) bool { return p.matched >= 0 })
	}
	s.tick++
}

func (s *sim) run(ticks int) {
	for range ticks {
		s.step()
	}
}

func lat(eu, us, ap int) map[string]int {
	m := map[string]int{}
	for r, v := range map[string]int{"eu-west": eu, "us-east": us, "ap-southeast": ap} {
		if v > 0 {
			m[r] = v
		}
	}
	return m
}

func defaultPolicy() Policy {
	return Policy{Default: "eu-west", Placeable: simRegions, WidenAfter: 20 * time.Second, MaxLatency: 150}
}

func TestSimPlacesInTheLowestWorstMemberLatencyRegion(t *testing.T) {
	s := newSim(t, 2, defaultPolicy())
	// A party of two whose members are in different places: eu-west is 20 for one and 140
	// for the other, us-east 95 and 90. The worst member decides: us-east (95) beats eu-west (140).
	party := s.arrive("party", 2, Worst([]map[string]int{lat(20, 95, 250), lat(140, 90, 220)}))
	if party.latency["eu-west"] != 140 || party.latency["us-east"] != 95 || party.latency["ap-southeast"] != 250 {
		t.Fatalf("worst-member latency %v", party.latency)
	}
	solo := s.arrive("solo-ap", 1, lat(230, 180, 30))
	s.step()
	if party.region != "us-east" || party.matched != 0 {
		t.Fatalf("party matched %d in %q, want at once in us-east", party.matched, party.region)
	}
	if solo.matched >= 0 {
		t.Fatalf("the lone ap-southeast player was matched in %s with nobody there", solo.region)
	}
}

func TestSimWidensOnlyAfterTheWaitAndWithinTheLimit(t *testing.T) {
	s := newSim(t, 2, defaultPolicy())
	// eu-player is alone in eu-west; ap-player's best is ap-southeast (40), then eu-west
	// (120, within 150), then us-east (190, over the limit).
	ap := s.arrive("ap-player", 1, lat(120, 190, 40))
	eu := s.arrive("eu-player", 1, lat(15, 85, 0))
	us := s.arrive("us-player", 1, lat(0, 25, 0))
	s.run(20)
	if ap.matched >= 0 || eu.matched >= 0 {
		t.Fatalf("matched before the wait: ap %d %s, eu %d %s", ap.matched, ap.region, eu.matched, eu.region)
	}
	s.step() // tick 20: ap-player has waited 20 s, eu-west opens to it
	if ap.matched != 20 || ap.region != "eu-west" || eu.region != "eu-west" {
		t.Fatalf("ap matched at %d in %q (eu %q), want 20 in eu-west", ap.matched, ap.region, eu.region)
	}
	// us-player's only region is us-east: it widens nowhere, however long it waits.
	s.run(200)
	if us.matched >= 0 {
		t.Fatalf("us-player was matched in %s without a second player there", us.region)
	}
}

func TestSimEligibilityOverTime(t *testing.T) {
	p := defaultPolicy()
	l := lat(120, 140, 40)
	for _, tc := range []struct {
		waited time.Duration
		want   []string
	}{
		{0, []string{"ap-southeast"}},
		{19 * time.Second, []string{"ap-southeast"}},
		{20 * time.Second, []string{"ap-southeast", "eu-west"}},
		{40 * time.Second, []string{"ap-southeast", "eu-west", "us-east"}},
	} {
		if got := Eligible(l, tc.waited, p); !slices.Equal(got, tc.want) {
			t.Errorf("after %s: %v, want %v", tc.waited, got, tc.want)
		}
	}
	// A party whose best region is already over the limit may still play there, and widens
	// only to regions no worse than it.
	far := lat(210, 200, 0)
	if got := Eligible(far, time.Hour, p); !slices.Equal(got, []string{"us-east"}) {
		t.Errorf("far party: %v, want [us-east] (eu-west at 210 is worse than its best)", got)
	}
	// No data, or data for no placeable region: the default region, today's behaviour.
	if got := Eligible(nil, time.Hour, p); !slices.Equal(got, []string{"eu-west"}) {
		t.Errorf("no data: %v", got)
	}
	if got := Eligible(map[string]int{"sa-east": 30}, time.Hour, p); !slices.Equal(got, []string{"eu-west"}) {
		t.Errorf("unknown region only: %v", got)
	}
	// Not region-aware at all: everyone in the default region.
	if got := Eligible(l, 0, Policy{Default: "default"}); !slices.Equal(got, []string{"default"}) {
		t.Errorf("single region: %v", got)
	}
	// Widening off.
	p.WidenAfter = 0
	if got := Eligible(l, time.Hour, p); !slices.Equal(got, []string{"ap-southeast"}) {
		t.Errorf("no widening: %v", got)
	}
}

func TestSimARegionWithoutCapacityIsSkipped(t *testing.T) {
	p := defaultPolicy()
	p.Placeable = []string{"us-east", "ap-southeast"} // eu-west is full
	s := newSim(t, 2, p)
	a := s.arrive("a", 1, lat(10, 80, 200))
	b := s.arrive("b", 1, lat(15, 70, 210))
	s.step()
	if a.region != "us-east" || b.region != "us-east" {
		t.Fatalf("placed in %q/%q, want us-east: eu-west has no capacity", a.region, b.region)
	}
}

// TestSimNoStarvation: a far player whose best region is empty shares eu-west with a steady
// stream of nearby players. Once it widens into eu-west it is the oldest party there, so it
// is in the very next match; nearby players keep being matched all along.
func TestSimNoStarvation(t *testing.T) {
	s := newSim(t, 4, defaultPolicy())
	far := s.arrive("far", 1, lat(140, 200, 35)) // best ap-southeast, nobody else there
	for i := range 120 {
		s.arrive(fmt.Sprintf("near-%d", i), 1, lat(10+i%20, 90, 0))
		if i%3 == 0 {
			s.arrive(fmt.Sprintf("pair-%d", i), 2, lat(25, 80, 0))
		}
		s.step()
	}
	if far.matched < 0 {
		t.Fatal("the far player was never matched")
	}
	if far.matched > 20 || far.region != "eu-west" {
		t.Fatalf("the far player was matched at tick %d in %q, want by tick 20 (its widening wait) in eu-west", far.matched, far.region)
	}
	// Nobody nearby waited long either, and every match was whole.
	worst := 0
	for _, p := range s.done {
		if p == far {
			continue
		}
		worst = max(worst, p.matched-p.arrived)
	}
	if worst > 3 {
		t.Fatalf("a nearby party waited %d ticks", worst)
	}
	for _, m := range s.matches {
		n := 0
		for _, p := range m {
			n += p.size
		}
		if n != 4 {
			t.Fatalf("a match of %d players", n)
		}
	}
}

// TestSimQueueOrder: regions are tried oldest anchor first. A party that widened into
// eu-west anchors both its queues; with equal anchors the operator's order (eu-west first)
// breaks the tie, and the region whose anchor is younger waits for the next pass.
func TestSimQueueOrder(t *testing.T) {
	s := newSim(t, 2, defaultPolicy())
	both := s.arrive("both", 1, lat(60, 50, 0)) // best us-east, eu-west once it has waited 20 s
	s.run(25)
	eu := s.arrive("eu", 1, lat(20, 0, 0))
	us := s.arrive("us", 1, lat(0, 20, 0))
	s.step()
	if both.region != "eu-west" || eu.region != "eu-west" || us.matched >= 0 {
		t.Fatalf("both=%s eu=%s us matched=%d", both.region, eu.region, us.matched)
	}
	// When the first region cannot fill a match, the next one is tried in the same pass.
	s = newSim(t, 2, defaultPolicy())
	both = s.arrive("both", 1, lat(60, 50, 0))
	s.run(25)
	us = s.arrive("us", 1, lat(0, 20, 0))
	s.step()
	if both.region != "us-east" || us.region != "us-east" {
		t.Fatalf("both=%s us=%s", both.region, us.region)
	}
}

func TestWorst(t *testing.T) {
	if got := Worst([]map[string]int{lat(10, 50, 0), nil}); got != nil {
		t.Errorf("a member without data: %v, want nil (default region)", got)
	}
	if got := Worst([]map[string]int{lat(10, 50, 0), lat(30, 0, 70)}); len(got) != 1 || got["eu-west"] != 30 {
		t.Errorf("only regions every member reported: %v", got)
	}
	if got := Worst([]map[string]int{lat(10, 0, 0), lat(0, 20, 0)}); got != nil {
		t.Errorf("no region in common: %v", got)
	}
	if got := Worst([]map[string]int{lat(10, 20, 30)}); len(got) != 3 {
		t.Errorf("solo: %v", got)
	}
}
