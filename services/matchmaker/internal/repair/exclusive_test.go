package repair

import (
	"context"
	"errors"
	"testing"

	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// A copy that does not hold the repair lock leaves the rows to the copy that does: it
// reads nothing and asks the Allocator nothing.
func TestAPassWithoutTheLockDoesNothing(t *testing.T) {
	s := &fakeStore{checks: []store.ReservationCheck{{MatchID: matchA, Formed: true}}}
	a := &fakeAllocator{}
	w := worker(s, a, nil, metrics.New())
	for _, answer := range []error{nil, errors.New("connection refused")} {
		w.Exclusive = func(context.Context, func(context.Context)) (bool, error) { return false, answer }
		w.pass(context.Background())
	}
	if len(s.resolved) != 0 || len(a.asked) != 0 {
		t.Errorf("a pass without the lock acted: resolved %v, asked %v", s.resolved, a.asked)
	}
}

// The copy that holds the lock runs the whole pass inside it.
func TestAPassWithTheLockRunsInsideIt(t *testing.T) {
	s := &fakeStore{checks: []store.ReservationCheck{{MatchID: matchA, Formed: true}}}
	w := worker(s, &fakeAllocator{}, nil, metrics.New())
	held := false
	w.Exclusive = func(ctx context.Context, fn func(context.Context)) (bool, error) {
		held = true
		fn(ctx)
		held = false
		return true, nil
	}
	s.onResolve = func() {
		if !held {
			t.Error("the pass ran outside the lock")
		}
	}
	w.pass(context.Background())
	if len(s.resolved) != 1 {
		t.Errorf("resolved %v, want the one formed check", s.resolved)
	}
}

// With no Exclusive (one copy, or a test) every pass runs, as before.
func TestAPassWithoutExclusiveRuns(t *testing.T) {
	s := &fakeStore{checks: []store.ReservationCheck{{MatchID: matchA, Formed: true}}}
	worker(s, &fakeAllocator{}, nil, metrics.New()).pass(context.Background())
	if len(s.resolved) != 1 {
		t.Errorf("resolved %v, want the one formed check", s.resolved)
	}
}
