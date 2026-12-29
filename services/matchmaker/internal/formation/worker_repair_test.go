package formation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// series reads one counter or histogram-count sample of a §10 series by its labels.
func series(t *testing.T, s *metrics.Series, name string, labels map[string]string) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(s.Collectors()...)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
	metric:
		for _, m := range f.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			for k, v := range labels {
				if got[k] != v {
					continue metric
				}
			}
			if m.GetHistogram() != nil {
				return float64(m.GetHistogram().GetSampleCount())
			}
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

// An attempt that asked for a server and cannot be sure none is held records its match for the
// repair pass when it hands its parties back (03-matchmaker §9): a reservation made and then not
// written (its release is best-effort), and a request whose answer was lost. One the Allocator
// answered plainly (no capacity, a refusal) and one that never reached the Allocator hold
// nothing, and record nothing.
func TestAFailedAttemptRecordsAReservationCheckOnlyWhenItMayHoldAServer(t *testing.T) {
	descriptor := json.RawMessage(`{"transport":"otomo-udp","region":"eu-1"}`)
	reserved := store.Placement{AllocationID: uuid.New().String(), Transport: "otomo-udp", Region: "eu-1", Descriptor: descriptor}
	cases := []struct {
		name      string
		placement *fakePlacement
		roster    Roster
		formErr   error
		check     bool
		abandoned float64
	}{
		{"the answer was lost", &fakePlacement{err: fmt.Errorf("reserve: %w", &allocation.UnavailableError{Status: 503})},
			fakeRoster{playersPerParty: 1}, nil, true, 1},
		{"reserved and not written", &fakePlacement{result: reserved},
			fakeRoster{playersPerParty: 1}, errors.New("postgres down"), true, 1},
		{"no capacity", &fakePlacement{err: fmt.Errorf("reserve: %w", &allocation.NoCapacityError{})},
			fakeRoster{playersPerParty: 1}, nil, false, 1},
		{"refused", &fakePlacement{err: fmt.Errorf("reserve: %w", &allocation.RefusedError{Status: 400})},
			fakeRoster{playersPerParty: 1}, nil, false, 1},
		{"never asked", &fakePlacement{result: reserved},
			fakeRoster{err: errors.New("session down")}, nil, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := &fakeQueue{results: []claimResult{{entries: newEntries(2, 1)}}, formErr: c.formErr}
			s := metrics.New()
			w := &Worker{Queue: q, Placement: c.placement, Roster: c.roster, Rules: poolsOf(2, testPool),
				Series: s, Logger: quietLogger()}

			at := w.Attempt(context.Background(), newLane())
			if at.Outcome == OutcomeFormed {
				t.Fatal("the attempt formed a match")
			}
			_, released, _ := q.snapshot()
			if !slices.Equal(released, []string{at.MatchID}) {
				t.Fatalf("released %v, want the attempt's claim once", released)
			}
			if got := slices.Contains(q.checked, at.MatchID); got != c.check {
				t.Fatalf("reservation check recorded = %v, want %v", got, c.check)
			}
			if got := series(t, s, "matchmaker_matches_total", map[string]string{"pool": testPool, "result": metrics.MatchAbandoned}); got != c.abandoned {
				t.Fatalf("matches_total{abandoned} = %v, want %v", got, c.abandoned)
			}
		})
	}
}

// A formed match is counted formed in its pool, each party's wait is observed in the pool it
// waited in, and match.found is counted as sent.
func TestAFormedMatchIsCounted(t *testing.T) {
	entries := newEntries(2, 1)
	for i := range entries {
		entries[i].PoolID = testPool
		entries[i].EnqueuedAt = time.Now().Add(-3 * time.Second)
	}
	q := &fakeQueue{results: []claimResult{{entries: entries}}}
	placement := &fakePlacement{result: store.Placement{AllocationID: uuid.New().String(), Transport: "otomo-udp",
		Region: "eu-1", Descriptor: json.RawMessage(`{"transport":"otomo-udp","region":"eu-1"}`)}}
	s := metrics.New()
	w := &Worker{Queue: q, Placement: placement, Roster: fakeRoster{playersPerParty: 1}, Rules: poolsOf(2, testPool),
		Found: &fakeFound{}, Series: s, Logger: quietLogger()}

	if at := w.Attempt(context.Background(), newLane()); at.Outcome != OutcomeFormed {
		t.Fatalf("outcome = %s (%s)", at.Outcome, at.Reason)
	}
	if got := series(t, s, "matchmaker_matches_total", map[string]string{"pool": testPool, "result": metrics.MatchFormed}); got != 1 {
		t.Errorf("formed = %v, want 1", got)
	}
	if got := series(t, s, "matchmaker_queue_wait_seconds", map[string]string{"pool": testPool, "outcome": metrics.WaitMatched}); got != 2 {
		t.Errorf("waits observed = %v, want one per party", got)
	}
	if got := series(t, s, "matchmaker_events_total", map[string]string{"type": metrics.EventFound, "result": metrics.EventOK}); got != 1 {
		t.Errorf("match.found ok = %v, want 1", got)
	}
	if len(q.checked) != 0 {
		t.Errorf("a formed match recorded a reservation check: %v", q.checked)
	}
}

// A lane that cannot fill a match counts a fill block for its pool, and an anchor that waited its
// max_wait is counted as a timeout, with its wait and the match.failed it was sent.
func TestABlockedLaneAndATimeoutAreCounted(t *testing.T) {
	anchor := newEntries(1, 1)[0]
	anchor.PoolID = testPool
	anchor.EnqueuedAt = time.Now().Add(-2 * time.Minute)
	q := &fakeQueue{expired: &anchor}
	s := metrics.New()
	w := &Worker{Queue: q, Roster: fakeRoster{playersPerParty: 1}, Rules: poolsOf(2, testPool),
		MaxWait: time.Minute, Timeouts: &fakeTimeouts{err: errors.New("session down")}, Series: s, Logger: quietLogger()}

	if at := w.Attempt(context.Background(), newLane()); at.Outcome != OutcomeTimedOut {
		t.Fatalf("outcome = %s, want timed_out", at.Outcome)
	}
	if at := w.Attempt(context.Background(), newLane()); at.Outcome != OutcomeNotEnough {
		t.Fatalf("outcome = %s, want not_enough", at.Outcome)
	}
	if got := series(t, s, "matchmaker_fill_blocked_total", map[string]string{"pool": testPool}); got != 2 {
		t.Errorf("fill blocked = %v, want 2 (both passes were short)", got)
	}
	if got := series(t, s, "matchmaker_matches_total", map[string]string{"pool": testPool, "result": metrics.MatchTimeout}); got != 1 {
		t.Errorf("timeouts = %v, want 1", got)
	}
	if got := series(t, s, "matchmaker_queue_wait_seconds", map[string]string{"pool": testPool, "outcome": metrics.WaitTimeout}); got != 1 {
		t.Errorf("timeout waits = %v, want 1", got)
	}
	if got := series(t, s, "matchmaker_events_total", map[string]string{"type": metrics.EventFailed, "result": metrics.EventError}); got != 1 {
		t.Errorf("match.failed error = %v, want 1", got)
	}
}

// The sweep's expired claims are counted.
func TestExpiredClaimsAreCounted(t *testing.T) {
	q := &fakeQueue{expiredCount: 3}
	s := metrics.New()
	w := &Worker{Queue: q, Rules: poolsOf(2, testPool), Series: s, Logger: quietLogger()}
	w.Once(context.Background())
	want := `
# HELP matchmaker_claims_expired_total Queue entries returned to the queue because the formation that claimed them did not finish in time.
# TYPE matchmaker_claims_expired_total counter
matchmaker_claims_expired_total 3
`
	reg := prometheus.NewRegistry()
	reg.MustRegister(s.Collectors()...)
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "matchmaker_claims_expired_total"); err != nil {
		t.Fatal(err)
	}
}

// A party Session no longer has (a staff force-disband while it was queued, #199) is withdrawn from
// the queue when formation finds it, and the attempt's other parties go back to wait. Without the
// withdrawal the dissolved party would be claimed and refused on every pass, and as the lane's
// oldest entry it would keep the whole lane from ever forming.
func TestADissolvedPartyIsWithdrawnAndTheRestWait(t *testing.T) {
	entries := newEntries(2, 1)
	gone := entries[1]
	q := &fakeQueue{results: []claimResult{{entries: entries}}}
	roster := &partyRoster{
		players: map[string][]string{entries[0].PartyID: {uuid.New().String()}},
		errs:    map[string]error{gone.PartyID: &session.PartyNotFoundError{PartyID: gone.PartyID}},
	}
	placement := &fakePlacement{}
	w := &Worker{Queue: q, Placement: placement, Roster: roster, Rules: poolsOf(2, testPool), Logger: quietLogger()}

	at := w.Attempt(context.Background(), newLane())
	if at.Outcome != OutcomeError {
		t.Fatalf("outcome = %s, want error", at.Outcome)
	}
	if !slices.Equal(q.withdrawn, []string{gone.EntryID + "/" + at.MatchID}) {
		t.Fatalf("withdrawn %v, want only the dissolved party's entry under this claim", q.withdrawn)
	}
	_, released, _ := q.snapshot()
	if !slices.Equal(released, []string{at.MatchID}) {
		t.Fatalf("released %v, want the claim returned so the other party waits", released)
	}
	if placement.calls != 0 {
		t.Fatal("a server was asked for a match with a party that does not exist")
	}

	// A roster that cannot be read for any other reason withdraws nothing: Session being down is
	// not a party that is gone.
	q = &fakeQueue{results: []claimResult{{entries: newEntries(2, 1)}}}
	w.Queue = q
	w.Roster = fakeRoster{err: errors.New("session down")}
	w.Attempt(context.Background(), newLane())
	if len(q.withdrawn) != 0 {
		t.Fatalf("withdrew %v on an unavailable Session", q.withdrawn)
	}
}
