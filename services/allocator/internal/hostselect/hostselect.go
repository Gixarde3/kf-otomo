// Package hostselect picks which player hosts a peer-hosted match (design 31 §2).
//
// Host selection is the Allocator's because it is "which server" (design 22 §6). The inputs
// are what the caller knows about each candidate from the SDK's connectivity probe (opt-in,
// platform flag, RTT and loss to the relay, when it was measured) plus what the Allocator
// knows on its own: how each candidate's past rooms ended. The package is pure — no clock,
// no database — so the policy is a function of its inputs and is tested as one.
package hostselect

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// Candidate is one player who might host, as the caller describes them. Every profile field
// is optional: a pointer is nil when the caller has no measurement, which is the honest
// answer for a player whose client never ran the probe.
type Candidate struct {
	PlayerID string     `json:"player_id"`
	OptIn    *bool      `json:"opt_in,omitempty"`
	CanHost  *bool      `json:"can_host,omitempty"`
	RTTms    *int       `json:"rtt_ms,omitempty"`
	LossPct  *float64   `json:"loss_pct,omitempty"`
	TestedAt *time.Time `json:"tested_at,omitempty"`
}

// profiled reports whether the candidate carries a probe result at all.
func (c Candidate) profiled() bool { return c.TestedAt != nil && c.RTTms != nil }

// bare reports whether the candidate carries no profile field at all.
func (c Candidate) bare() bool {
	return c.OptIn == nil && c.CanHost == nil && c.RTTms == nil && c.LossPct == nil && c.TestedAt == nil
}

// Stats is a candidate's record as a host over the policy's window: rooms hosted (every
// room that ended for a reason the host could cause) and how many of them ended cleanly.
type Stats struct {
	Hosted int
	Clean  int
}

// Reliability is (clean+1)/(hosted+2): a newcomer starts at 0.5 and moves with evidence.
func (s Stats) Reliability() float64 {
	return float64(s.Clean+1) / float64(s.Hosted+2)
}

// Policy is the per-request tuning, from the pool or lobby rules (design 31 §5) with the
// Allocator's defaults filling what the caller left out.
type Policy struct {
	// MaxHostRTTms is the largest RTT to the relay a host may have.
	MaxHostRTTms int
	// MaxLossPct is the loss to the relay at or above which a player cannot host.
	MaxLossPct float64
	// ProbeMaxAge is how old a probe may be.
	ProbeMaxAge time.Duration
	// RequireOptIn refuses a candidate that did not opt in (an absent opt_in is "no").
	RequireOptIn bool
	// AllowUnprofiled makes a bare candidate — one that carries no profile field at all,
	// because the caller has no host profile for it yet (Session's SE-1 has not landed) —
	// eligible, ranked after every profiled one. A candidate with any profile field is
	// always judged strictly. Off by default; staging turns it on for Go bots and the
	// matchmaker's id-only candidates.
	AllowUnprofiled bool
	// MinRoomsForReliability and MinReliability bar a candidate with a poor record: at
	// least that many rooms hosted and a reliability below the floor.
	MinRoomsForReliability int
	MinReliability         float64
}

// DefaultPolicy is design 31 §2's rule.
func DefaultPolicy() Policy {
	return Policy{
		MaxHostRTTms:           120,
		MaxLossPct:             2,
		ProbeMaxAge:            15 * time.Minute,
		RequireOptIn:           true,
		MinRoomsForReliability: 5,
		MinReliability:         0.6,
	}
}

// Request is one selection: the candidates, their records, and the party leader who wins a
// tie (empty when there is none).
type Request struct {
	Now        time.Time
	Candidates []Candidate
	Stats      map[string]Stats
	LeaderID   string
	Policy     Policy
}

// Decision is the answer: the chosen host, or none, and why each candidate was refused, for
// a log line and a test.
type Decision struct {
	HostPlayerID string
	Refused      map[string]string
}

// Selector is the seam a different policy plugs into. Default is the one that ships.
type Selector interface {
	Select(Request) Decision
}

// Default is design 31's deterministic policy:
//
//  1. eligible: opt_in ∧ can_host ∧ probe younger than ProbeMaxAge ∧ loss < MaxLossPct ∧
//     rtt ≤ MaxHostRTTms ∧ not (hosted ≥ 5 ∧ reliability < 0.6);
//  2. among the eligible, the minimum of rtt × (2 − reliability), because every client's path
//     is rtt(client, proxy) + rtt(proxy, host) and the host's RTT is paid by all of them;
//  3. ties go to the party leader, then to the lowest player id, so two Allocators given the
//     same request pick the same host.
type Default struct{}

// Select implements Selector.
func (Default) Select(req Request) Decision {
	d := Decision{Refused: map[string]string{}}
	type scored struct {
		id       string
		profiled bool
		score    float64
	}
	var eligible []scored
	for _, c := range req.Candidates {
		id := strings.ToLower(c.PlayerID)
		if reason := refusal(req, c); reason != "" {
			d.Refused[id] = reason
			continue
		}
		st := req.Stats[id]
		s := scored{id: id, profiled: c.profiled(), score: math.Inf(1)}
		if s.profiled {
			s.score = float64(*c.RTTms) * (2 - st.Reliability())
		}
		eligible = append(eligible, s)
	}
	if len(eligible) == 0 {
		return d
	}
	leader := strings.ToLower(req.LeaderID)
	slices.SortFunc(eligible, func(a, b scored) int {
		if a.profiled != b.profiled {
			if a.profiled {
				return -1
			}
			return 1
		}
		if a.score != b.score {
			if a.score < b.score {
				return -1
			}
			return 1
		}
		if (a.id == leader) != (b.id == leader) {
			if a.id == leader {
				return -1
			}
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	d.HostPlayerID = eligible[0].id
	return d
}

// refusal returns why c cannot host, or "" when it can.
func refusal(req Request, c Candidate) string {
	p := req.Policy
	st := req.Stats[strings.ToLower(c.PlayerID)]
	if p.MinRoomsForReliability > 0 && st.Hosted >= p.MinRoomsForReliability && st.Reliability() < p.MinReliability {
		return fmt.Sprintf("reliability %.2f over %d rooms", st.Reliability(), st.Hosted)
	}
	if c.bare() {
		if p.AllowUnprofiled {
			return ""
		}
		return "no host profile"
	}
	if c.CanHost == nil || !*c.CanHost {
		return "platform cannot host"
	}
	if c.OptIn != nil && !*c.OptIn {
		return "opted out"
	}
	if p.RequireOptIn && c.OptIn == nil {
		return "did not opt in"
	}
	if !c.profiled() {
		return "no connectivity probe"
	}
	if p.ProbeMaxAge > 0 && req.Now.Sub(*c.TestedAt) >= p.ProbeMaxAge {
		return "probe too old"
	}
	if c.LossPct != nil && *c.LossPct >= p.MaxLossPct {
		return fmt.Sprintf("loss %.1f%%", *c.LossPct)
	}
	if p.MaxHostRTTms > 0 && *c.RTTms > p.MaxHostRTTms {
		return fmt.Sprintf("rtt %d ms", *c.RTTms)
	}
	return ""
}

// MaxCandidates is the most candidates one request may name: a peer-hosted match has at most
// eight players.
const MaxCandidates = 8

// Validate checks a request's candidates against the wire contract and returns their player
// ids lowercased. isUUID is the caller's UUID check, so this package needs no copy of it.
func Validate(cands []Candidate, isUUID func(string) bool) ([]string, error) {
	if len(cands) < 1 || len(cands) > MaxCandidates {
		return nil, fmt.Errorf("host_candidates must name between 1 and %d players", MaxCandidates)
	}
	seen := make(map[string]bool, len(cands))
	ids := make([]string, 0, len(cands))
	for i, c := range cands {
		if !isUUID(c.PlayerID) {
			return nil, fmt.Errorf("host_candidates[%d].player_id %q is not a UUID", i, c.PlayerID)
		}
		id := strings.ToLower(c.PlayerID)
		if seen[id] {
			return nil, fmt.Errorf("host_candidates names %q more than once", id)
		}
		seen[id] = true
		if c.RTTms != nil && (*c.RTTms < 0 || *c.RTTms > 10_000) {
			return nil, fmt.Errorf("host_candidates[%d].rtt_ms %d must be between 0 and 10000", i, *c.RTTms)
		}
		if c.LossPct != nil && (*c.LossPct < 0 || *c.LossPct > 100 || math.IsNaN(*c.LossPct)) {
			return nil, fmt.Errorf("host_candidates[%d].loss_pct must be between 0 and 100", i)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// Override is the per-request part of a policy a caller may set (design 31 §5: the pool's
// or lobby's "host" block). A nil field keeps the Allocator's default.
type Override struct {
	MaxHostRTTms *int  `json:"max_host_rtt_ms,omitempty"`
	RequireOptIn *bool `json:"require_opt_in,omitempty"`
}

// Apply returns p with o's fields applied. A nil o returns p.
func (o *Override) Apply(p Policy) Policy {
	if o == nil {
		return p
	}
	if o.MaxHostRTTms != nil {
		p.MaxHostRTTms = *o.MaxHostRTTms
	}
	if o.RequireOptIn != nil {
		p.RequireOptIn = *o.RequireOptIn
	}
	return p
}

// ValidateOverride checks the caller's bounds.
func ValidateOverride(o *Override) error {
	if o != nil && o.MaxHostRTTms != nil && (*o.MaxHostRTTms < 1 || *o.MaxHostRTTms > 1000) {
		return fmt.Errorf("host_policy.max_host_rtt_ms %d must be between 1 and 1000", *o.MaxHostRTTms)
	}
	return nil
}
