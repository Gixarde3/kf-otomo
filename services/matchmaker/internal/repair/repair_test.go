package repair

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// fakeStore records what the pass did to the rows.
type fakeStore struct {
	mu       sync.Mutex
	checks   []store.ReservationCheck
	active   []store.ActiveMatch
	parties  map[string][]string // what EndPlaced answers per match
	endErr   error
	resolved []string
	deferred map[string]time.Duration
	marked   []string
	ended    [][3]string // match, allocation, reason
	// onResolve, when set, runs on each ResolveReservationCheck.
	onResolve func()
}

func (s *fakeStore) DueReservationChecks(context.Context, int) ([]store.ReservationCheck, error) {
	return s.checks, nil
}

func (s *fakeStore) DeferReservationCheck(_ context.Context, matchID string, delay time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deferred == nil {
		s.deferred = map[string]time.Duration{}
	}
	s.deferred[matchID] = delay
	return nil
}

func (s *fakeStore) ResolveReservationCheck(_ context.Context, matchID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolved = append(s.resolved, matchID)
	if s.onResolve != nil {
		s.onResolve()
	}
	return nil
}

func (s *fakeStore) ActiveMatchesToCheck(context.Context, time.Duration, int) ([]store.ActiveMatch, error) {
	return s.active, nil
}

func (s *fakeStore) MarkMatchChecked(_ context.Context, matchID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marked = append(s.marked, matchID)
	return nil
}

func (s *fakeStore) EndPlaced(_ context.Context, matchID, allocationID, reason string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endErr != nil {
		return nil, s.endErr
	}
	s.ended = append(s.ended, [3]string{matchID, allocationID, reason})
	return s.parties[matchID], nil
}

// fakeAllocator answers Match from a table and records releases.
type fakeAllocator struct {
	mu         sync.Mutex
	held       map[string]allocation.Held
	matchErr   map[string]error
	releaseErr error
	asked      []string
	released   []string
}

func (a *fakeAllocator) Match(_ context.Context, matchID string) (allocation.Held, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, matchID)
	if err := a.matchErr[matchID]; err != nil {
		return allocation.Held{}, err
	}
	held, ok := a.held[matchID]
	if !ok {
		return allocation.Held{}, fmt.Errorf("match %s: %w", matchID, allocation.ErrNotHeld)
	}
	return held, nil
}

func (a *fakeAllocator) Release(_ context.Context, allocationID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.releaseErr != nil {
		return a.releaseErr
	}
	a.released = append(a.released, allocationID)
	return nil
}

// fakeReturns records each party told its match ended.
type fakeReturns struct {
	mu   sync.Mutex
	told [][3]string // match, party, reason
	err  error
}

func (r *fakeReturns) MatchReturned(_ context.Context, matchID, partyID, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.told = append(r.told, [3]string{matchID, partyID, reason})
	return r.err
}

const (
	matchA = "aaaaaaaa-0000-4000-8000-000000000001"
	matchB = "aaaaaaaa-0000-4000-8000-000000000002"
	allocA = "bbbbbbbb-0000-4000-8000-000000000001"
	allocB = "bbbbbbbb-0000-4000-8000-000000000002"
	partyA = "cccccccc-0000-4000-8000-000000000001"
	partyB = "cccccccc-0000-4000-8000-000000000002"
)

func worker(s Store, a Allocator, r Returns, m *metrics.Series) *Worker {
	w := &Worker{Store: s, Allocator: a, Metrics: m, Interval: time.Second, Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}
	if r != nil {
		w.Returns = r
	}
	return w
}

// repairs reads one matchmaker_repairs_total series.
func repairs(t *testing.T, m *metrics.Series, kind, result string) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(m.Collectors()...)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "matchmaker_repairs_total" {
			continue
		}
		for _, metric := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range metric.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["kind"] == kind && labels["result"] == result {
				return metric.GetCounter().GetValue()
			}
		}
	}
	t.Fatalf("no matchmaker_repairs_total{kind=%q,result=%q}", kind, result)
	return 0
}

// A formation that did not write its match is settled by what the Allocator holds for it: a live
// reservation is released, and nothing held or an allocation already over needs nothing. Each is
// resolved once it is settled, and a match that was written after all is never released: its
// server is the one people are playing on.
func TestAReservationCheckReleasesOnlyWhatIsStillHeld(t *testing.T) {
	const live, ended, never, formed = "d0000000-0000-4000-8000-000000000001", "d0000000-0000-4000-8000-000000000002",
		"d0000000-0000-4000-8000-000000000003", "d0000000-0000-4000-8000-000000000004"
	s := &fakeStore{checks: []store.ReservationCheck{{MatchID: live}, {MatchID: ended}, {MatchID: never}, {MatchID: formed, Formed: true}}}
	a := &fakeAllocator{held: map[string]allocation.Held{
		live:   {AllocationID: allocA, Status: "reserved"},
		ended:  {AllocationID: allocB, Status: "ended", EndReason: "released"},
		formed: {AllocationID: allocB, Status: "active"},
	}}
	m := metrics.New()

	worker(s, a, nil, m).Once(context.Background())

	if !slices.Equal(a.released, []string{allocA}) {
		t.Errorf("released %v, want only the live reservation %s", a.released, allocA)
	}
	if slices.Contains(a.asked, formed) {
		t.Error("the Allocator was asked about a match that was written; nothing about it needs settling")
	}
	if !slices.Equal(s.resolved, []string{live, ended, never, formed}) {
		t.Errorf("resolved %v, want all four", s.resolved)
	}
	if len(s.deferred) != 0 {
		t.Errorf("deferred %v, want none", s.deferred)
	}
	for result, want := range map[string]float64{metrics.RepairReleased: 1, metrics.RepairNothingHeld: 2, metrics.RepairFormed: 1} {
		if got := repairs(t, m, metrics.RepairReservation, result); got != want {
			t.Errorf("repairs{reservation,%s} = %v, want %v", result, got, want)
		}
	}
}

// A check the pass cannot settle (the Allocator cannot be asked, or the release fails) is kept
// and put off, not resolved: resolving it would leave a server held that nothing will release.
func TestAnUnsettledReservationCheckIsKeptAndPutOff(t *testing.T) {
	s := &fakeStore{checks: []store.ReservationCheck{{MatchID: matchA, Attempts: 2}, {MatchID: matchB}}}
	a := &fakeAllocator{
		held:       map[string]allocation.Held{matchB: {AllocationID: allocB, Status: "active"}},
		matchErr:   map[string]error{matchA: &allocation.UnavailableError{Status: 503}},
		releaseErr: &allocation.UnavailableError{Status: 502},
	}
	m := metrics.New()

	worker(s, a, nil, m).Once(context.Background())

	if len(s.resolved) != 0 {
		t.Fatalf("resolved %v, want none", s.resolved)
	}
	if got := s.deferred[matchA]; got != 4*time.Second {
		t.Errorf("a third failure waits %v, want 4s (the interval doubled per earlier attempt)", got)
	}
	if got := s.deferred[matchB]; got != time.Second {
		t.Errorf("a first failure waits %v, want the interval", got)
	}
	if got := repairs(t, m, metrics.RepairReservation, metrics.RepairRetried); got != 2 {
		t.Errorf("repairs{reservation,retried} = %v, want 2", got)
	}
}

// An active match whose allocation has ended is ended with the reason the Allocator gives, and each
// party it freed is told match.returned, exactly as the callback would have done (design/19 MM-6).
// One whose server is still up is only marked as checked.
func TestAnActiveMatchWhoseServerIsGoneIsEnded(t *testing.T) {
	s := &fakeStore{
		active:  []store.ActiveMatch{{MatchID: matchA, AllocationID: allocA, PoolID: "duo"}, {MatchID: matchB, AllocationID: allocB, PoolID: "duo"}},
		parties: map[string][]string{matchA: {partyA, partyB}},
	}
	a := &fakeAllocator{held: map[string]allocation.Held{
		matchA: {AllocationID: allocA, Status: "ended", EndReason: "server_dead"},
		matchB: {AllocationID: allocB, Status: "active"},
	}}
	r := &fakeReturns{}
	m := metrics.New()

	worker(s, a, r, m).Once(context.Background())

	if !slices.Equal(s.ended, [][3]string{{matchA, allocA, "server_dead"}}) {
		t.Fatalf("ended %v, want only %s on its own allocation for server_dead", s.ended, matchA)
	}
	want := [][3]string{{matchA, partyA, "server_dead"}, {matchA, partyB, "server_dead"}}
	if !slices.Equal(r.told, want) {
		t.Errorf("told %v, want %v", r.told, want)
	}
	if !slices.Equal(s.marked, []string{matchB}) {
		t.Errorf("marked %v, want the live match only", s.marked)
	}
	if len(a.released) != 0 {
		t.Errorf("released %v; ending a match never releases anything", a.released)
	}
	if got := repairs(t, m, metrics.RepairMatchEnd, metrics.RepairEnded); got != 1 {
		t.Errorf("repairs{match_end,ended} = %v, want 1", got)
	}
	if got := repairs(t, m, metrics.RepairMatchEnd, metrics.RepairLive); got != 1 {
		t.Errorf("repairs{match_end,live} = %v, want 1", got)
	}
}

// The Allocator answers a match's live allocation first, so an answer naming another allocation
// means this match's own is over; it is ended with the generic reason, since the reason given
// belongs to the other allocation. An end the callback already made frees no parties, and the
// pass tells nobody a second time.
func TestAnActiveMatchOnAReplacedAllocationIsEndedOnce(t *testing.T) {
	s := &fakeStore{
		active:  []store.ActiveMatch{{MatchID: matchA, AllocationID: allocA}, {MatchID: matchB, AllocationID: allocB}},
		parties: map[string][]string{matchA: {partyA}},
	}
	a := &fakeAllocator{held: map[string]allocation.Held{
		matchA: {AllocationID: allocB, Status: "reserved"},
		matchB: {AllocationID: allocB, Status: "expired", EndReason: "expired"},
	}}
	r := &fakeReturns{}

	worker(s, a, r, metrics.New()).Once(context.Background())

	if !slices.Equal(s.ended, [][3]string{{matchA, allocA, reasonServerGone}, {matchB, allocB, "expired"}}) {
		t.Fatalf("ended %v", s.ended)
	}
	if !slices.Equal(r.told, [][3]string{{matchA, partyA, reasonServerGone}}) {
		t.Errorf("told %v, want only %s's party (the other end had already been delivered)", r.told, matchA)
	}
}

// An Allocator that says it never held an active match's allocation is disagreeing with this
// service, not reporting a dead server: nothing is ended on that answer, and it is counted and
// logged. An Allocator that cannot be asked leaves the match unmarked, so it is asked again first.
func TestAnActiveMatchIsNotEndedOnAnAnswerThatProvesNothing(t *testing.T) {
	s := &fakeStore{active: []store.ActiveMatch{{MatchID: matchA, AllocationID: allocA}, {MatchID: matchB, AllocationID: allocB}}}
	a := &fakeAllocator{
		held:     map[string]allocation.Held{},
		matchErr: map[string]error{matchB: &allocation.UnavailableError{Status: 503}},
	}
	var logs bytes.Buffer
	w := worker(s, a, &fakeReturns{}, metrics.New())
	w.Logger = slog.New(slog.NewJSONHandler(&logs, nil))

	w.Once(context.Background())

	if len(s.ended) != 0 {
		t.Fatalf("ended %v on an answer that proves nothing", s.ended)
	}
	if !slices.Equal(s.marked, []string{matchA}) {
		t.Errorf("marked %v, want the never-held match only (the unanswered one is asked again first)", s.marked)
	}
	if got := repairs(t, w.Metrics, metrics.RepairMatchEnd, metrics.RepairUnknown); got != 1 {
		t.Errorf("repairs{match_end,unknown} = %v, want 1", got)
	}
	if got := repairs(t, w.Metrics, metrics.RepairMatchEnd, metrics.RepairRetried); got != 1 {
		t.Errorf("repairs{match_end,retried} = %v, want 1", got)
	}
	if !strings.Contains(logs.String(), "never held an active match") {
		t.Errorf("the disagreement was not logged for an operator: %s", logs.String())
	}
}

// A store that cannot end the match leaves it to the next pass and tells nobody.
func TestAMatchTheStoreCannotEndIsAskedAgain(t *testing.T) {
	s := &fakeStore{
		active: []store.ActiveMatch{{MatchID: matchA, AllocationID: allocA}},
		endErr: errors.New("postgres down"),
	}
	a := &fakeAllocator{held: map[string]allocation.Held{matchA: {AllocationID: allocA, Status: "ended", EndReason: "ended"}}}
	r := &fakeReturns{}

	worker(s, a, r, metrics.New()).Once(context.Background())

	if len(r.told) != 0 || len(s.marked) != 0 {
		t.Fatalf("told %v, marked %v; a match that was not ended must stay first in line", r.told, s.marked)
	}
}

// The wait after a failure doubles per attempt from the interval and stops at an hour.
func TestBackoffDoublesToAnHour(t *testing.T) {
	for _, c := range []struct {
		attempts int
		want     time.Duration
	}{{0, 30 * time.Second}, {1, time.Minute}, {3, 4 * time.Minute}, {7, time.Hour}, {1000, time.Hour}} {
		if got := backoff(30*time.Second, c.attempts); got != c.want {
			t.Errorf("backoff(30s, %d) = %v, want %v", c.attempts, got, c.want)
		}
	}
}

// Run passes once at start and then every interval, and stops with its context.
func TestRunPassesUntilStopped(t *testing.T) {
	s := &countingStore{fakeStore: &fakeStore{}}
	w := worker(s, &fakeAllocator{}, nil, nil)
	w.Interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for s.passes() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop with its context")
	}
	if s.passes() < 3 {
		t.Fatalf("passes = %d in 5s at a 10ms interval", s.passes())
	}
}

type countingStore struct {
	*fakeStore
	mu sync.Mutex
	n  int
}

func (c *countingStore) DueReservationChecks(ctx context.Context, limit int) ([]store.ReservationCheck, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.fakeStore.DueReservationChecks(ctx, limit)
}

func (c *countingStore) passes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// The matches_total{result="ended"} a repair end adds is labelled with the match's pool.
func TestARepairEndIsCountedUnderItsPool(t *testing.T) {
	s := &fakeStore{
		active:  []store.ActiveMatch{{MatchID: matchA, AllocationID: allocA, PoolID: "squad"}},
		parties: map[string][]string{matchA: {partyA}},
	}
	a := &fakeAllocator{held: map[string]allocation.Held{matchA: {AllocationID: allocA, Status: "ended", EndReason: "ended"}}}
	m := metrics.New()
	worker(s, a, &fakeReturns{}, m).Once(context.Background())

	reg := prometheus.NewRegistry()
	reg.MustRegister(m.Collectors()...)
	want := `
# HELP matchmaker_matches_total Matches by result: formed, abandoned before it was written, ended, and queues ended at max_wait.
# TYPE matchmaker_matches_total counter
matchmaker_matches_total{pool="squad",result="ended"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "matchmaker_matches_total"); err != nil {
		t.Fatal(err)
	}
}
