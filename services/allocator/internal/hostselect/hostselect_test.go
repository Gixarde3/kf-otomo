package hostselect

import (
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// probed is a fully profiled, eligible candidate with the given RTT.
func probed(id string, rtt int) Candidate {
	return Candidate{
		PlayerID: id, OptIn: ptr(true), CanHost: ptr(true),
		RTTms: ptr(rtt), LossPct: ptr(0.5), TestedAt: ptr(now.Add(-time.Minute)),
	}
}

const (
	alice = "00000000-0000-4000-8000-00000000000a"
	bob   = "00000000-0000-4000-8000-00000000000b"
	carol = "00000000-0000-4000-8000-00000000000c"
)

func pick(t *testing.T, req Request) Decision {
	t.Helper()
	if req.Now.IsZero() {
		req.Now = now
	}
	if req.Policy == (Policy{}) {
		req.Policy = DefaultPolicy()
	}
	return Default{}.Select(req)
}

func TestLowestRTTWins(t *testing.T) {
	d := pick(t, Request{Candidates: []Candidate{probed(alice, 60), probed(bob, 30), probed(carol, 90)}})
	if d.HostPlayerID != bob {
		t.Fatalf("host = %q, want bob", d.HostPlayerID)
	}
}

// TestReliabilityWeighsRTT: a slightly slower host with a clean record beats a faster one
// that drops rooms: 40×(2−0.92) ≈ 43 < 35×(2−0.5) = 52.5.
func TestReliabilityWeighsRTT(t *testing.T) {
	d := pick(t, Request{
		Candidates: []Candidate{probed(alice, 35), probed(bob, 40)},
		Stats:      map[string]Stats{alice: {Hosted: 4, Clean: 1}, bob: {Hosted: 10, Clean: 10}},
	})
	if d.HostPlayerID != bob {
		t.Fatalf("host = %q, want bob", d.HostPlayerID)
	}
}

func TestTiesGoToTheLeaderThenTheLowestID(t *testing.T) {
	cands := []Candidate{probed(carol, 50), probed(bob, 50), probed(alice, 50)}
	if d := pick(t, Request{Candidates: cands, LeaderID: carol}); d.HostPlayerID != carol {
		t.Fatalf("with a leader: host = %q, want carol", d.HostPlayerID)
	}
	if d := pick(t, Request{Candidates: cands}); d.HostPlayerID != alice {
		t.Fatalf("without a leader: host = %q, want alice", d.HostPlayerID)
	}
}

func TestDeterministicAcrossOrder(t *testing.T) {
	a := pick(t, Request{Candidates: []Candidate{probed(alice, 50), probed(bob, 50)}})
	b := pick(t, Request{Candidates: []Candidate{probed(bob, 50), probed(alice, 50)}})
	if a.HostPlayerID != b.HostPlayerID {
		t.Fatalf("order changed the answer: %q vs %q", a.HostPlayerID, b.HostPlayerID)
	}
}

func TestEligibilityRules(t *testing.T) {
	cases := map[string]struct {
		mutate func(*Candidate)
		stats  Stats
		want   string
	}{
		"opted out":        {mutate: func(c *Candidate) { c.OptIn = ptr(false) }, want: "opted out"},
		"no opt-in":        {mutate: func(c *Candidate) { c.OptIn = nil }, want: "did not opt in"},
		"web build":        {mutate: func(c *Candidate) { c.CanHost = ptr(false) }, want: "platform cannot host"},
		"no platform flag": {mutate: func(c *Candidate) { c.CanHost = nil }, want: "platform cannot host"},
		"stale probe":      {mutate: func(c *Candidate) { c.TestedAt = ptr(now.Add(-16 * time.Minute)) }, want: "probe too old"},
		"lossy":            {mutate: func(c *Candidate) { c.LossPct = ptr(2.0) }, want: "loss"},
		"slow":             {mutate: func(c *Candidate) { c.RTTms = ptr(121) }, want: "rtt"},
		"no probe":         {mutate: func(c *Candidate) { c.TestedAt = nil }, want: "no connectivity probe"},
		"unreliable":       {mutate: func(*Candidate) {}, stats: Stats{Hosted: 5, Clean: 2}, want: "reliability"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := probed(alice, 50)
			tc.mutate(&c)
			d := pick(t, Request{Candidates: []Candidate{c}, Stats: map[string]Stats{alice: tc.stats}})
			if d.HostPlayerID != "" {
				t.Fatalf("picked %q, want nobody", d.HostPlayerID)
			}
			if !strings.Contains(d.Refused[alice], tc.want) {
				t.Fatalf("refusal = %q, want it to mention %q", d.Refused[alice], tc.want)
			}
		})
	}
}

// TestAFewBadRoomsDoNotBar: under five rooms the record only weighs, it never bars.
func TestAFewBadRoomsDoNotBar(t *testing.T) {
	d := pick(t, Request{Candidates: []Candidate{probed(alice, 50)}, Stats: map[string]Stats{alice: {Hosted: 4}}})
	if d.HostPlayerID != alice {
		t.Fatalf("host = %q, want alice", d.HostPlayerID)
	}
}

func TestBareCandidates(t *testing.T) {
	bare := []Candidate{{PlayerID: bob}, {PlayerID: alice}}
	if d := pick(t, Request{Candidates: bare}); d.HostPlayerID != "" {
		t.Fatalf("bare candidates picked %q under the default policy", d.HostPlayerID)
	}
	p := DefaultPolicy()
	p.AllowUnprofiled = true
	if d := pick(t, Request{Candidates: bare, Policy: p}); d.HostPlayerID != alice {
		t.Fatalf("host = %q, want alice (lowest id)", d.HostPlayerID)
	}
	// A profiled candidate always outranks a bare one, however slow it is within the cap.
	mixed := append([]Candidate{probed(carol, 119)}, bare...)
	if d := pick(t, Request{Candidates: mixed, Policy: p}); d.HostPlayerID != carol {
		t.Fatalf("host = %q, want carol", d.HostPlayerID)
	}
}

func TestReliabilityPrior(t *testing.T) {
	if got := (Stats{}).Reliability(); got != 0.5 {
		t.Fatalf("newcomer reliability = %v, want 0.5", got)
	}
}

func TestValidate(t *testing.T) {
	isUUID := func(s string) bool { return len(s) == 36 }
	if _, err := Validate(nil, isUUID); err == nil {
		t.Error("accepted no candidates")
	}
	if _, err := Validate([]Candidate{{PlayerID: alice}, {PlayerID: strings.ToUpper(alice)}}, isUUID); err == nil {
		t.Error("accepted a duplicate in another case")
	}
	if _, err := Validate([]Candidate{{PlayerID: "x"}}, isUUID); err == nil {
		t.Error("accepted a non-UUID")
	}
	if _, err := Validate([]Candidate{{PlayerID: alice, LossPct: ptr(101.0)}}, isUUID); err == nil {
		t.Error("accepted loss over 100")
	}
	ids, err := Validate([]Candidate{{PlayerID: strings.ToUpper(alice)}}, isUUID)
	if err != nil || ids[0] != alice {
		t.Errorf("Validate = %v, %v", ids, err)
	}
}
