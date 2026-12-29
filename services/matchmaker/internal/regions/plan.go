// Package regions is region-aware matchmaking (design/43): which regions a queued party may
// be matched in, which region a match is formed in, and the catalogue of regions this
// control plane can place in.
//
// The decision is pure (Eligible, Plan): a party's worst-member latency per region, how long
// it has waited and the policy in, the regions it may be matched in out, so the placement
// rules are tested without a database (sim_test.go). The store applies them inside its claim
// transaction, on the database's clock.
package regions

import (
	"slices"
	"time"
)

// Policy is how regions are chosen. The zero value is not region-aware: every party is
// matched in Default, which is what a single-region deployment does.
type Policy struct {
	// Default is where a party without latency data plays: the deployment's own region
	// (MATCHMAKER_REGION), today's behaviour.
	Default string
	// Placeable are the regions that can take a match now, in the operator's order (the
	// tie-break between equal latencies). A region without capacity is left out, so a party
	// goes to its best region among those that have room.
	Placeable []string
	// WidenAfter is the wait after which a party may also be matched in its next-best
	// region, and again after each further WidenAfter in the one after that. Zero or less
	// never widens.
	WidenAfter time.Duration
	// MaxLatency is the worst-member latency, in milliseconds, a widened region may have.
	// A party's best region is always eligible whatever its latency: otherwise a party far
	// from every region could never play.
	MaxLatency int
}

// Regional reports whether the policy chooses between regions at all.
func (p Policy) Regional() bool { return len(p.Placeable) > 0 }

// Eligible is the regions a party may be matched in now, best first: its best placeable
// region (lowest worst-member latency, ties in Placeable's order), then each next-best one
// once the party has waited one more WidenAfter, as long as that region's latency is within
// MaxLatency (or no worse than the best region's, for a party whose best is already over it).
//
// latency is the party's worst-member latency per region in milliseconds; a region it has
// no figure for is not one it can be placed in. A party with no figure for any placeable
// region plays in Default.
func Eligible(latency map[string]int, waited time.Duration, p Policy) []string {
	if len(latency) == 0 || !p.Regional() {
		return []string{p.Default}
	}
	ranked := Rank(latency, p.Placeable)
	if len(ranked) == 0 {
		return []string{p.Default}
	}
	best := latency[ranked[0]]
	limit := max(p.MaxLatency, best)
	out := []string{ranked[0]}
	if p.WidenAfter <= 0 {
		return out
	}
	for k, region := range ranked[1:] {
		if waited < time.Duration(k+1)*p.WidenAfter {
			break
		}
		if latency[region] > limit {
			break // ranked by latency: every later region is further still
		}
		out = append(out, region)
	}
	return out
}

// Rank orders the placeable regions the party has a latency for, lowest first; equal
// latencies keep placeable's order.
func Rank(latency map[string]int, placeable []string) []string {
	var out []string
	for _, r := range placeable {
		if _, ok := latency[r]; ok {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return latency[a] - latency[b] })
	return out
}

// Candidate is one queued party as Plan sees it.
type Candidate struct {
	Size    int
	Waited  time.Duration
	Latency map[string]int
}

// Plan chooses one match from candidates (in FIFO order, oldest first): the region and
// the indices of the parties to play in it, or "" and nil when no region can fill a match
// of matchSize with whole parties.
//
// Each region is its own queue: the parties eligible there, in FIFO order. The regions are
// tried oldest anchor first (the region whose first eligible party has waited longest), and
// in each the oldest party is placed first and the others first-fit, as one region always
// did (03-matchmaker R14). That order is the fairness rule: a party that widens into a
// region joins it with its whole wait, so it is ahead of everyone who queued after it there,
// and a party far from every region still anchors its best one. Nobody is starved by a
// stream of parties closer to a region than they are.
func Plan(candidates []Candidate, matchSize int, p Policy) (string, []int) {
	queues := Queues(candidates, p)
	for _, region := range Order(queues, p) {
		if picked := SelectSizes(candidates, queues[region], matchSize); picked != nil {
			return region, picked
		}
	}
	return "", nil
}

// Queues is each region's queue: the indices of the candidates eligible there, in order.
func Queues(candidates []Candidate, p Policy) map[string][]int {
	queues := map[string][]int{}
	for i, c := range candidates {
		for _, r := range Eligible(c.Latency, c.Waited, p) {
			queues[r] = append(queues[r], i)
		}
	}
	return queues
}

// Order is the regions of queues to try: oldest anchor first, then the operator's order.
func Order(queues map[string][]int, p Policy) []string {
	order := make([]string, 0, len(queues))
	for r := range queues {
		order = append(order, r)
	}
	pos := func(r string) int {
		if i := slices.Index(p.Placeable, r); i >= 0 {
			return i
		}
		return len(p.Placeable)
	}
	slices.SortFunc(order, func(a, b string) int {
		if d := queues[a][0] - queues[b][0]; d != 0 {
			return d
		}
		if d := pos(a) - pos(b); d != 0 {
			return d
		}
		if a < b {
			return -1
		}
		return 1
	})
	return order
}

// SelectSizes is R14 over the candidates at indices: from the first, add each party that
// fits the slots left, skip one that would overshoot, stop at zero; nil when matchSize is
// not reached.
func SelectSizes(candidates []Candidate, indices []int, matchSize int) []int {
	var picked []int
	left := matchSize
	for _, i := range indices {
		if candidates[i].Size > left {
			continue
		}
		picked = append(picked, i)
		left -= candidates[i].Size
		if left == 0 {
			return picked
		}
	}
	return nil
}

// Worst folds the latencies of a party's members into the party's: for each region every
// member reported, the highest member's figure. A region any member has no figure for is
// left out, and so is the whole party (nil) when any member reported nothing: such a party
// plays in the default region, as every party did before latencies existed.
func Worst(members []map[string]int) map[string]int {
	if len(members) == 0 {
		return nil
	}
	out := map[string]int{}
	for r, ms := range members[0] {
		out[r] = ms
	}
	for _, m := range members[1:] {
		if len(m) == 0 {
			return nil
		}
		for r, ms := range out {
			theirs, ok := m[r]
			if !ok {
				delete(out, r)
				continue
			}
			out[r] = max(ms, theirs)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
