package metrics

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Every series 03-matchmaker §10 names is registered under its name, and the fixed-label ones
// exist at zero before anything happens, so an alert can tell "nothing yet" from "missing".
func TestEverySeriesIsRegisteredAndTheFixedOnesStartAtZero(t *testing.T) {
	s := New()
	reg := prometheus.NewRegistry()
	reg.MustRegister(s.Collectors()...)

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	names := map[string]bool{}
	for _, f := range families {
		names[f.GetName()] = true
	}
	for _, want := range []string{
		"matchmaker_claims_expired_total",
		"matchmaker_repairs_total",
		"matchmaker_events_total",
		"matchmaker_allocator_calls_total",
	} {
		if !names[want] {
			t.Errorf("%s is not exported before the first event", want)
		}
	}
	if got := testutil.ToFloat64(s.repairs.WithLabelValues(RepairReservation, RepairReleased)); got != 0 {
		t.Errorf("a repair series starts at %v, want 0", got)
	}
	if got := testutil.ToFloat64(s.events.WithLabelValues(EventFound, EventOK)); got != 0 {
		t.Errorf("an event series starts at %v, want 0", got)
	}
}

// Each observation lands on the series and labels the spec gives it.
func TestObservationsLandOnTheirSeries(t *testing.T) {
	s := New()

	s.QueueWait("duo", WaitMatched, 3*time.Second)
	s.QueueWait("duo", WaitTimeout, 90*time.Second)
	s.FillBlocked("duo")
	s.FillBlocked("duo")
	s.Match("duo", MatchFormed)
	s.Match("duo", MatchEnded)
	s.ClaimsExpired(3)
	s.ClaimsExpired(0)
	s.Repair(RepairMatchEnd, RepairEnded)
	s.Event(EventReturned, nil)
	s.Event(EventReturned, errors.New("session down"))
	s.AllocatorCall("no_capacity", 20*time.Millisecond)

	if got := testutil.CollectAndCount(s.queueWait); got != 2 {
		t.Errorf("queue wait series = %d, want one per outcome", got)
	}
	if got := testutil.ToFloat64(s.fillBlocked.WithLabelValues("duo")); got != 2 {
		t.Errorf("fill blocked = %v, want 2", got)
	}
	if got := testutil.ToFloat64(s.matches.WithLabelValues("duo", MatchFormed)); got != 1 {
		t.Errorf("formed = %v, want 1", got)
	}
	if got := testutil.ToFloat64(s.matches.WithLabelValues("duo", MatchEnded)); got != 1 {
		t.Errorf("ended = %v, want 1", got)
	}
	if got := testutil.ToFloat64(s.claimsExpired); got != 3 {
		t.Errorf("claims expired = %v, want 3", got)
	}
	if got := testutil.ToFloat64(s.repairs.WithLabelValues(RepairMatchEnd, RepairEnded)); got != 1 {
		t.Errorf("repairs = %v, want 1", got)
	}
	if got := testutil.ToFloat64(s.events.WithLabelValues(EventReturned, EventOK)); got != 1 {
		t.Errorf("returned ok = %v, want 1", got)
	}
	if got := testutil.ToFloat64(s.events.WithLabelValues(EventReturned, EventError)); got != 1 {
		t.Errorf("returned error = %v, want 1", got)
	}
	if got := testutil.ToFloat64(s.allocatorCalls.WithLabelValues("no_capacity")); got != 1 {
		t.Errorf("allocator calls = %v, want 1", got)
	}
	if got := testutil.CollectAndCount(s.allocatorSeconds); got != 1 {
		t.Errorf("allocator seconds series = %d, want 1", got)
	}
}

// A nil *Series observes nothing and does not panic: a worker built without metrics still works.
func TestANilSeriesIsSafe(t *testing.T) {
	var s *Series
	s.QueueWait("p", WaitMatched, time.Second)
	s.FillBlocked("p")
	s.Match("p", MatchFormed)
	s.ClaimsExpired(1)
	s.Repair(RepairMatchEnd, RepairEnded)
	s.Event(EventFound, nil)
	s.AllocatorCall("created", time.Millisecond)
}

// The depth is read from the store at scrape time, one series per pool the rules name, zero for
// a pool nobody is waiting in, and nothing at all when the store cannot answer: a stale number
// would keep a stalled-queue alert firing, or quiet, on the last thing read.
func TestQueueDepthIsReadAtScrapeTime(t *testing.T) {
	depth := map[string]int{"duo": 3}
	var fail error
	d := NewQueueDepth(func(context.Context) (map[string]int, error) { return depth, fail },
		func() []string { return []string{"duo", "squad"} }, nil)

	want := `
# HELP matchmaker_queue_depth Parties waiting in each pool's queue, queued or claimed by a formation.
# TYPE matchmaker_queue_depth gauge
matchmaker_queue_depth{pool="duo"} 3
matchmaker_queue_depth{pool="squad"} 0
`
	if err := testutil.CollectAndCompare(d, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}

	depth = map[string]int{"duo": 1, "retired": 2}
	want = `
# HELP matchmaker_queue_depth Parties waiting in each pool's queue, queued or claimed by a formation.
# TYPE matchmaker_queue_depth gauge
matchmaker_queue_depth{pool="duo"} 1
matchmaker_queue_depth{pool="retired"} 2
matchmaker_queue_depth{pool="squad"} 0
`
	if err := testutil.CollectAndCompare(d, strings.NewReader(want)); err != nil {
		t.Fatalf("a pool the rules no longer name still has parties waiting and must be shown: %v", err)
	}

	fail = errors.New("postgres down")
	if got := testutil.CollectAndCount(d); got != 0 {
		t.Fatalf("series when the store cannot answer = %d, want none", got)
	}
}
