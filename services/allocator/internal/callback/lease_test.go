package callback

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests run two drains as two Allocator copies would: separate Notifiers sharing
// one database (design/38-replica-audit.md, risk 5). The lease is shortened so a test
// can outlast it, and the owner is slow, so a lease taken on a whole batch would run out
// before the drain reached the batch's end.

// slowOwner is an owner that takes delay to answer each callback with status, and
// counts the callbacks by allocation. When block is set, the first callback is held
// until the caller goes away, which is what a copy killed mid-request looks like.
type slowOwner struct {
	server *httptest.Server
	delay  time.Duration
	status int

	mu      sync.Mutex
	byAlloc map[string]int
	total   int
	block   bool
	// arrived is closed when the first callback reaches the owner. release is closed
	// at cleanup, so a held callback cannot keep the server from closing even when its
	// caller's disconnect is not noticed.
	arrived chan struct{}
	release chan struct{}
}

func newSlowOwner(t *testing.T, delay time.Duration, status int, block bool) *slowOwner {
	t.Helper()
	o := &slowOwner{delay: delay, status: status, block: block, byAlloc: map[string]int{}, arrived: make(chan struct{}), release: make(chan struct{})}
	o.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/session/allocations/"), "/ended")
		o.mu.Lock()
		o.byAlloc[id]++
		o.total++
		first := o.total == 1
		o.mu.Unlock()
		if first {
			close(o.arrived)
			if o.block {
				select {
				case <-r.Context().Done():
				case <-o.release:
				}
				return
			}
		}
		select {
		case <-time.After(o.delay):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(o.status)
	}))
	t.Cleanup(o.server.Close)
	// Cleanups run last first, so this unblocks a held callback before Close waits on it.
	t.Cleanup(func() { close(o.release) })
	return o
}

func (o *slowOwner) counts() (map[string]int, int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	m := make(map[string]int, len(o.byAlloc))
	for k, v := range o.byAlloc {
		m[k] = v
	}
	return m, o.total
}

// newCopy is one Allocator copy's drain, pointed at owner, with a short lease.
func newCopy(db *pgxpool.Pool, owner *slowOwner, lease time.Duration) *Notifier {
	n := New(db, owner.server.URL, callbackKey, &http.Client{Timeout: 5 * time.Second}, nil, discardLogger())
	n.lease = lease
	return n
}

func pendingCount(t *testing.T, db *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := db.QueryRow(t.Context(), `SELECT count(*) FROM allocation WHERE callback_pending`).Scan(&n); err != nil {
		t.Fatalf("count pending callbacks: %v", err)
	}
	return n
}

// TestTwoCopiesSendEachRowOnceToASlowOwner is risk 5 itself: a backlog whose delivery
// takes several leases' worth of time, drained by two live copies at once. Each row must
// reach the owner exactly once.
func TestTwoCopiesSendEachRowOnceToASlowOwner(t *testing.T) {
	db := openDB(t)
	const lease = time.Second
	// 12 rows at 200ms each is 2.4s of delivery: more than two leases, so a batch claim
	// would have let the other copy re-claim and resend the batch's tail.
	owner := newSlowOwner(t, 200*time.Millisecond, http.StatusNoContent, false)
	ids := insertEndedMany(t, db, 12)
	copies := []*Notifier{newCopy(db, owner, lease), newCopy(db, owner, lease)}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make([]error, len(copies))
	for i, n := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each copy keeps ticking, as Run would, until the outbox is empty.
			for ctx.Err() == nil {
				if _, _, err := n.Drain(ctx); err != nil {
					errs[i] = err
					return
				}
				var left int
				if err := db.QueryRow(ctx, `SELECT count(*) FROM allocation WHERE callback_pending`).Scan(&left); err != nil {
					errs[i] = err
					return
				}
				if left == 0 {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("copy %d: %v", i, err)
		}
	}

	seen, total := owner.counts()
	for _, id := range ids {
		if seen[id] != 1 {
			t.Errorf("allocation %s reached the owner %d times, want exactly 1", id, seen[id])
		}
	}
	if total != len(ids) {
		t.Errorf("the owner saw %d callbacks, want %d", total, len(ids))
	}
	if left := pendingCount(t, db); left != 0 {
		t.Errorf("%d callbacks still pending", left)
	}
}

// TestKilledCopyIsDeliveredByTheOtherAfterItsLease kills one copy in the middle of a
// POST, without any cleanup. The row stays leased (nobody else sends it while the lease
// could still be the dead copy's), and once the lease runs out the other copy delivers
// it. The interrupted attempt was never recorded, so the attempt count stays 0.
func TestKilledCopyIsDeliveredByTheOtherAfterItsLease(t *testing.T) {
	db := openDB(t)
	const lease = time.Second
	owner := newSlowOwner(t, 0, http.StatusNoContent, true)
	id := insertEnded(t, db, "server_dead")
	a, b := newCopy(db, owner, lease), newCopy(db, owner, lease)

	actx, kill := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, _, err := a.Drain(actx)
		done <- err
	}()
	select {
	case <-owner.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("copy a never sent the callback")
	}
	kill()
	if err := <-done; err == nil {
		t.Fatal("the killed copy's Drain returned no error, want its context's")
	}
	killedAt := time.Now()

	row := getOutbox(t, db, id)
	if !row.pending || !row.nextAtFuture || row.attempts != 0 {
		t.Fatalf("after the kill: %+v, want pending, still leased, 0 attempts", row)
	}
	// While the lease may still be the dead copy's, b leaves the row alone.
	if sent, failed, err := b.Drain(t.Context()); err != nil || sent != 0 || failed != 0 {
		t.Fatalf("b inside the lease: Drain = (%d, %d, %v), want (0, 0, nil)", sent, failed, err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		sent, _, err := b.Drain(t.Context())
		if err != nil {
			t.Fatalf("b: Drain: %v", err)
		}
		if sent == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("b never delivered the dead copy's row")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if waited := time.Since(killedAt); waited < lease/2 {
		t.Errorf("b delivered %v after the kill, before the lease could have run out", waited)
	}

	if _, total := owner.counts(); total != 2 {
		t.Errorf("the owner saw %d callbacks, want 2 (the killed one and b's redelivery)", total)
	}
	row = getOutbox(t, db, id)
	if row.pending || row.attempts != 0 {
		t.Errorf("after b's delivery: %+v, want delivered with 0 attempts", row)
	}
}

// TestTwoCopiesCountEachFailedAttemptOnce drives a party end against an owner that
// always fails, with both copies draining every round. Each POST must add exactly one
// to callback_attempts, and the row must be given up after maxAttempts POSTs, not
// half as many.
func TestTwoCopiesCountEachFailedAttemptOnce(t *testing.T) {
	db := openDB(t)
	const lease = time.Second
	owner := newSlowOwner(t, 100*time.Millisecond, http.StatusInternalServerError, false)
	id := insertEnded(t, db, "ended")
	copies := []*Notifier{newCopy(db, owner, lease), newCopy(db, owner, lease)}

	for round := 1; round <= 3*maxAttempts; round++ {
		var wg sync.WaitGroup
		errs := make([]error, len(copies))
		for i, n := range copies {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, errs[i] = n.Drain(t.Context())
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d, copy %d: %v", round, i, err)
			}
		}

		row := getOutbox(t, db, id)
		_, total := owner.counts()
		if int(row.attempts) != total {
			t.Fatalf("round %d: callback_attempts = %d after %d POSTs, want one per POST", round, row.attempts, total)
		}
		if !row.pending {
			break
		}
		// Skip the backoff so the next round has the row due again.
		if _, err := db.Exec(t.Context(), `
			UPDATE allocation SET callback_next_at = now() - interval '1 second'
			WHERE allocation_id = $1::text::uuid AND callback_pending`, id); err != nil {
			t.Fatalf("round %d: make the row due: %v", round, err)
		}
	}

	row := getOutbox(t, db, id)
	if row.pending {
		t.Fatal("the party end is still pending, want given up")
	}
	if row.attempts != maxAttempts {
		t.Errorf("given up at callback_attempts = %d, want %d", row.attempts, maxAttempts)
	}
	if _, total := owner.counts(); total != maxAttempts {
		t.Errorf("the owner saw %d POSTs before the give-up, want %d", total, maxAttempts)
	}
}

// TestExpiredLeaseCannotOverwriteTheNewClaim checks the lease token: a drain whose
// lease ran out (a stalled copy) cannot record a failure or a delivery over the copy that
// claimed the row after it, and the new claimer's own write still lands.
func TestExpiredLeaseCannotOverwriteTheNewClaim(t *testing.T) {
	db := openDB(t)
	const lease = 500 * time.Millisecond
	owner := newSlowOwner(t, 0, http.StatusNoContent, false)
	id := insertEnded(t, db, "ended")
	stale, fresh := newCopy(db, owner, lease), newCopy(db, owner, lease)

	old, ok, err := stale.claim(t.Context())
	if err != nil || !ok {
		t.Fatalf("first claim = (%v, %v)", ok, err)
	}
	time.Sleep(lease + 200*time.Millisecond)
	cur, ok, err := fresh.claim(t.Context())
	if err != nil || !ok {
		t.Fatalf("claim after the lease ran out = (%v, %v), want the row", ok, err)
	}
	if !cur.leaseUntil.After(old.leaseUntil) {
		t.Fatalf("new lease %v is not after the old one %v", cur.leaseUntil, old.leaseUntil)
	}

	if held, err := stale.recordFailure(t.Context(), old, old.attempts+1); err != nil || held {
		t.Fatalf("stale recordFailure = (%v, %v), want (false, nil)", held, err)
	}
	if held, err := stale.markDelivered(t.Context(), old); err != nil || held {
		t.Fatalf("stale markDelivered = (%v, %v), want (false, nil)", held, err)
	}
	row := getOutbox(t, db, id)
	if !row.pending || row.attempts != 0 || !row.nextAtFuture {
		t.Fatalf("after the stale writes: %+v, want untouched (pending, 0 attempts, leased)", row)
	}

	if held, err := fresh.markDelivered(t.Context(), cur); err != nil || !held {
		t.Fatalf("current markDelivered = (%v, %v), want (true, nil)", held, err)
	}
	if row := getOutbox(t, db, id); row.pending {
		t.Error("the current claimer's delivery did not clear the row")
	}
}
