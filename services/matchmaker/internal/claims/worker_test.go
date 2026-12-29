package claims_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/claims"
)

// fakeSweeper counts the sweeps it is asked for, returns what it is told to, and signals each call
// so a test can wait for the loop to tick without sleeping a fixed time.
type fakeSweeper struct {
	mu      sync.Mutex
	calls   int
	batches []int
	emitted int
	err     error
	signal  chan struct{}
}

func newFakeSweeper() *fakeSweeper {
	return &fakeSweeper{signal: make(chan struct{}, 64)}
}

func (f *fakeSweeper) ClaimPending(_ context.Context, limit int) (int, error) {
	f.mu.Lock()
	f.calls++
	f.batches = append(f.batches, limit)
	emitted, err := f.emitted, f.err
	f.mu.Unlock()
	select {
	case f.signal <- struct{}{}:
	default:
	}
	return emitted, err
}

func (f *fakeSweeper) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// waitFor blocks until the sweeper has been called at least n times.
func (f *fakeSweeper) waitFor(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for f.count() < n {
		select {
		case <-f.signal:
		case <-deadline:
			t.Fatalf("the worker swept %d times, want at least %d", f.count(), n)
		}
	}
}

// TestWorkerSweepsRepeatedlyAndStopsOnCancel: the loop sweeps at its interval and returns when the
// context is cancelled, which is what makes it safe to start before the listeners and forget.
func TestWorkerSweepsRepeatedlyAndStopsOnCancel(t *testing.T) {
	fake := newFakeSweeper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		(&claims.Worker{Sweeper: fake, Interval: 5 * time.Millisecond}).Run(ctx)
		close(done)
	}()

	fake.waitFor(t, 3)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the worker did not stop when its context was cancelled")
	}
	stopped := fake.count()
	time.Sleep(30 * time.Millisecond)
	if after := fake.count(); after != stopped {
		t.Fatalf("the worker swept %d more times after it returned", after-stopped)
	}
}

// TestWorkerKeepsGoingAfterAFailedSweep: one failure is one failure. The claim is still pending, so
// the next tick is the retry — a worker that stopped would leave every later match's claim sitting
// there.
func TestWorkerKeepsGoingAfterAFailedSweep(t *testing.T) {
	fake := newFakeSweeper()
	fake.err = errors.New("economy is down")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		(&claims.Worker{Sweeper: fake, Interval: 5 * time.Millisecond}).Run(ctx)
		close(done)
	}()
	fake.waitFor(t, 3)
	cancel()
	<-done
}

// TestOnceUsesTheConfiguredBatch: the batch is how many pending claims one sweep may send, so a
// restart's backlog is worked in slices rather than in one long pass.
func TestOnceUsesTheConfiguredBatch(t *testing.T) {
	fake := newFakeSweeper()
	fake.emitted = 2
	worker := &claims.Worker{Sweeper: fake, Batch: 8}
	emitted, err := worker.Once(t.Context())
	if err != nil || emitted != 2 {
		t.Fatalf("Once = %d, %v; want 2", emitted, err)
	}
	if len(fake.batches) != 1 || fake.batches[0] != 8 {
		t.Fatalf("batches = %v, want one sweep of 8", fake.batches)
	}
}

// TestDefaultsAreUsable: a Worker with nothing configured still sweeps a batch of eight once a
// second, so a caller cannot accidentally build one that never looks.
func TestDefaultsAreUsable(t *testing.T) {
	fake := newFakeSweeper()
	if _, err := (&claims.Worker{Sweeper: fake}).Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(fake.batches) != 1 || fake.batches[0] != 8 {
		t.Fatalf("default batch = %v, want 8", fake.batches)
	}
}
