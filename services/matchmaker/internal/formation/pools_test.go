package formation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/matchmaker/internal/rules"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// expandingRules is the spec's §8.1 shape: a pool of eight that expands to duo after 30 s, a duo
// pool, and a pool whose lobby does not take the lanes these tests use.
func expandingRules() *rules.Rules {
	return &rules.Rules{DefaultPool: "default", Pools: map[string]rules.Pool{
		"default": {MatchSize: 8, PartyMaxSize: 4, Transport: "otomo-udp",
			Queue: rules.Queue{ExpandAfterSeconds: 30, MaxWaitSeconds: 180, ExpandTo: []string{"practice-only", "duo"}}},
		"duo": {MatchSize: 2, PartyMaxSize: 2, Transport: "photon",
			Queue: rules.Queue{ExpandAfterSeconds: 30, MaxWaitSeconds: 60}},
		"practice-only": {MatchSize: 2, PartyMaxSize: 2, Transport: "otomo-udp",
			Lobby: map[string][]string{"mode": {"practice"}},
			Queue: rules.Queue{MaxWaitSeconds: 60}},
	}}
}

// The claim is asked for the lane's pool as the rules give it: its size, its party limit, its
// expand_after, and the expand_to targets whose lobby takes the lane's settings, in order.
func TestAttemptClaimsWithThePoolsPolicy(t *testing.T) {
	r := expandingRules()
	q := &fakeQueue{}
	w := &Worker{Queue: q, Roster: fakeRoster{playersPerParty: 1}, Rules: func() *rules.Rules { return r },
		Metrics: NewMetrics(), Logger: quietLogger()}

	w.Attempt(context.Background(), store.Lane{PoolID: "default", SettingsKey: "mode=standard"})
	if len(q.policies) != 1 {
		t.Fatalf("claims = %d, want 1", len(q.policies))
	}
	got := q.policies[0]
	want := store.Policy{MatchSize: 8, PartyMaxSize: 4, ExpandAfter: 30 * time.Second,
		ExpandTo: []store.Target{{PoolID: "duo", MatchSize: 2, PartyMaxSize: 2}}}
	if got.MatchSize != want.MatchSize || got.PartyMaxSize != want.PartyMaxSize ||
		got.ExpandAfter != want.ExpandAfter || !slices.Equal(got.ExpandTo, want.ExpandTo) {
		t.Fatalf("policy = %+v, want %+v (practice-only does not take mode=standard)", got, want)
	}
}

// A match filled by expansion is the target pool's: it is written in that lane and placed on that
// pool's transport (R16).
func TestAnExpandedMatchIsTheTargetPools(t *testing.T) {
	r := expandingRules()
	duo := store.Lane{PoolID: "duo", SettingsKey: "mode=standard"}
	q := &fakeQueue{results: []claimResult{{entries: newEntries(1, 2), lane: &duo}}}
	placement := &fakePlacement{result: store.Placement{Transport: "photon", Region: "eu-1"}}
	w := &Worker{Queue: q, Placement: placement, Roster: fakeRoster{playersPerParty: 2},
		Rules: func() *rules.Rules { return r }, Metrics: NewMetrics(), Logger: quietLogger()}

	at := w.Attempt(context.Background(), store.Lane{PoolID: "default", SettingsKey: "mode=standard"})
	if at.Outcome != OutcomeFormed || at.Pool != "duo" {
		t.Fatalf("attempt = %s in pool %q (%s), want formed in duo", at.Outcome, at.Pool, at.Reason)
	}
	if placement.last.Transport != "photon" || placement.last.Lane != duo {
		t.Fatalf("placement asked for %+v, want duo's lane on duo's transport, photon", placement.last)
	}
	_, _, formations := q.snapshot()
	if len(formations) != 1 || formations[0].Lane != duo {
		t.Fatalf("formations = %+v, want one in duo's lane", formations)
	}
}

// With no rules loaded, and for a pool the rules do not name, nothing is claimed: there is no size
// to form to and no constant to fall back on.
func TestAttemptFormsNothingWithoutAPool(t *testing.T) {
	for name, loaded := range map[string]func() *rules.Rules{
		"no rules loaded":    func() *rules.Rules { return nil },
		"no Rules wired":     nil,
		"a pool not in them": poolsOf(4, "another-pool"),
	} {
		t.Run(name, func(t *testing.T) {
			q := &fakeQueue{results: []claimResult{{entries: newEntries(2, 2)}}}
			metrics := NewMetrics()
			w := &Worker{Queue: q, Roster: fakeRoster{playersPerParty: 2}, Rules: loaded,
				Metrics: metrics, Logger: quietLogger()}
			at := w.Attempt(context.Background(), newLane())
			if at.Outcome != OutcomeNoRules {
				t.Fatalf("outcome = %s, want no_rules", at.Outcome)
			}
			if claims, _, _ := q.snapshot(); len(claims) != 0 {
				t.Fatalf("claims = %d, want none", len(claims))
			}
			if got := testutil.ToFloat64(metrics.attempts.WithLabelValues(OutcomeNoRules)); got != 1 {
				t.Fatalf("attempts{result=no_rules} = %v, want 1", got)
			}
		})
	}
}

type fakeTimeouts struct {
	parties []string
	err     error
}

func (f *fakeTimeouts) TimedOut(ctx context.Context, partyID string) error {
	f.parties = append(f.parties, partyID)
	return f.err
}

// R15 through the worker: a lane that cannot fill a match fails its anchor once it has waited the
// pool's max_wait, tells that party's members, and says so in the attempt and the metric.
func TestAShortLaneTimesOutItsAnchorAtMaxWait(t *testing.T) {
	anchor := newEntries(1, 3)[0]
	q := &fakeQueue{expired: &anchor}
	timeouts := &fakeTimeouts{}
	metrics := NewMetrics()
	r := expandingRules()
	w := &Worker{Queue: q, Roster: fakeRoster{playersPerParty: 1}, Rules: func() *rules.Rules { return r },
		Timeouts: timeouts, Metrics: metrics, Logger: quietLogger()}

	at := w.Attempt(context.Background(), store.Lane{PoolID: "default", SettingsKey: "mode=standard"})
	if at.Outcome != OutcomeTimedOut || at.Players != 3 {
		t.Fatalf("attempt = %s with %d players (%s), want timed_out for the party of three", at.Outcome, at.Players, at.Reason)
	}
	if !slices.Equal(q.maxWaits, []time.Duration{180 * time.Second}) {
		t.Fatalf("FailExpiredAnchor asked with %v, want the pool's max_wait of 180s", q.maxWaits)
	}
	if !slices.Equal(timeouts.parties, []string{anchor.PartyID}) {
		t.Fatalf("parties told = %v, want the anchor's %s", timeouts.parties, anchor.PartyID)
	}
	if got := testutil.ToFloat64(metrics.attempts.WithLabelValues(OutcomeTimedOut)); got != 1 {
		t.Fatalf("attempts{result=timed_out} = %v, want 1", got)
	}

	// Nothing waited long enough on the next attempt: it is short, and nobody is told anything.
	at = w.Attempt(context.Background(), store.Lane{PoolID: "default", SettingsKey: "mode=standard"})
	if at.Outcome != OutcomeNotEnough || len(timeouts.parties) != 1 {
		t.Fatalf("second attempt = %s, told %v; want not_enough and nobody new", at.Outcome, timeouts.parties)
	}
}

// MATCHMAKER_QUEUE_MAX_WAIT replaces the pool's max_wait, for load tests.
func TestMaxWaitOverridesThePools(t *testing.T) {
	q := &fakeQueue{}
	r := expandingRules()
	w := &Worker{Queue: q, Roster: fakeRoster{playersPerParty: 1}, Rules: func() *rules.Rules { return r },
		MaxWait: 5 * time.Second, Metrics: NewMetrics(), Logger: quietLogger()}
	w.Attempt(context.Background(), store.Lane{PoolID: "duo", SettingsKey: "mode=standard"})
	if !slices.Equal(q.maxWaits, []time.Duration{5 * time.Second}) {
		t.Fatalf("FailExpiredAnchor asked with %v, want the override of 5s", q.maxWaits)
	}
}

// A member who was not told is logged; the entry stays failed, and the attempt is still a timeout.
func TestATimeoutNobodyWasToldOfIsStillATimeout(t *testing.T) {
	anchor := newEntries(1, 1)[0]
	q := &fakeQueue{expired: &anchor}
	r := expandingRules()
	w := &Worker{Queue: q, Roster: fakeRoster{playersPerParty: 1}, Rules: func() *rules.Rules { return r },
		Timeouts: &fakeTimeouts{err: errors.New("session is down")}, Metrics: NewMetrics(), Logger: quietLogger()}
	if at := w.Attempt(context.Background(), store.Lane{PoolID: "duo", SettingsKey: "mode=standard"}); at.Outcome != OutcomeTimedOut {
		t.Fatalf("outcome = %s, want timed_out", at.Outcome)
	}
}

// A claim that fails for any reason other than a short lane is not a timeout: R15 is only for a
// lane that could not fill a match.
func TestAClaimErrorIsNotATimeout(t *testing.T) {
	anchor := newEntries(1, 1)[0]
	q := &fakeQueue{expired: &anchor, results: []claimResult{{err: fmt.Errorf("postgres is down")}}}
	r := expandingRules()
	w := &Worker{Queue: q, Roster: fakeRoster{playersPerParty: 1}, Rules: func() *rules.Rules { return r },
		Timeouts: &fakeTimeouts{}, Metrics: NewMetrics(), Logger: quietLogger()}
	if at := w.Attempt(context.Background(), store.Lane{PoolID: "duo", SettingsKey: uuid.New().String()}); at.Outcome != OutcomeError {
		t.Fatalf("outcome = %s, want error", at.Outcome)
	}
	if len(q.maxWaits) != 0 {
		t.Fatalf("FailExpiredAnchor was asked %v after a claim error", q.maxWaits)
	}
}
