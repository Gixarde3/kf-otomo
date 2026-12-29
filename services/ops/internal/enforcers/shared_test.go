package enforcers_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
)

// memStore is the shared record in memory, counting writes.
type memStore struct {
	mu      sync.Mutex
	rows    map[string]enforcers.Entry
	writes  int
	readErr error
}

func newMemStore() *memStore { return &memStore{rows: map[string]enforcers.Entry{}} }

func (m *memStore) WriteEnforcers(_ context.Context, entries []enforcers.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range entries {
		k := string(e.Role) + "/" + e.Instance
		if have, ok := m.rows[k]; !ok || !e.LastSeen.Before(have.LastSeen) {
			m.rows[k] = e
		}
		m.writes++
	}
	return nil
}

func (m *memStore) ReadEnforcers(_ context.Context, since time.Time, _ int) ([]enforcers.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readErr != nil {
		return nil, m.readErr
	}
	var out []enforcers.Entry
	for _, e := range m.rows {
		if !e.LastSeen.Before(since) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (m *memStore) PruneEnforcers(context.Context, time.Time) error { return nil }

func (m *memStore) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

// TestFlushWritesOnAChangeOrWhenTheRowIsStale: an enforcer polling every few seconds at
// one revision costs one write per WriteEvery, not one per poll; a new revision is
// written on the next flush.
func TestFlushWritesOnAChangeOrWhenTheRowIsStale(t *testing.T) {
	ctx := context.Background()
	m := newMemStore()
	tr := enforcers.NewShared(m, nil)
	at := t0
	poll := func(rev string) {
		tr.Observe(servicekey.RoleGateway, "gw-1", rev, at)
		if err := tr.Flush(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	poll(`"5"`)
	for i := 0; i < 4; i++ { // 12 s of polls at the same revision
		at = at.Add(3 * time.Second)
		poll(`"5"`)
	}
	if n := m.count(); n != 1 {
		t.Fatalf("%d writes for one revision inside WriteEvery, want 1", n)
	}
	at = at.Add(3 * time.Second) // 15 s after the first write
	poll(`"5"`)
	if n := m.count(); n != 2 {
		t.Fatalf("%d writes once the row is WriteEvery old, want 2", n)
	}
	at = at.Add(time.Second)
	poll(`"6"`)
	if n := m.count(); n != 3 {
		t.Fatalf("%d writes after a new revision, want 3", n)
	}
}

// TestSeenIsTheUnionOfEveryCopy: the latest poll wins per role and instance, whichever
// copy saw it; when the store cannot be read, a copy reports its own polls.
func TestSeenIsTheUnionOfEveryCopy(t *testing.T) {
	ctx := context.Background()
	m := newMemStore()
	a, b := enforcers.NewShared(m, nil), enforcers.NewShared(m, nil)
	a.Observe(servicekey.RoleGateway, "gw-1", `"5"`, t0)
	a.Observe(servicekey.RoleAuth, "au-1", `"5"`, t0)
	if err := a.Flush(ctx, t0); err != nil {
		t.Fatal(err)
	}
	b.Observe(servicekey.RoleGateway, "gw-1", `"6"`, t0.Add(time.Second)) // newer, not flushed yet

	got := b.Seen(ctx, t0.Add(2*time.Second))
	if len(got) != 2 || got[0].Role != servicekey.RoleAuth || got[1].HeldRevision != 6 {
		t.Fatalf("B sees %+v", got)
	}
	if got := a.Seen(ctx, t0.Add(2*time.Second)); len(got) != 2 || got[1].HeldRevision != 5 {
		t.Fatalf("A sees %+v before B flushed", got)
	}

	m.readErr = errors.New("down")
	if got := b.Seen(ctx, t0.Add(2*time.Second)); len(got) != 1 || got[0].HeldRevision != 6 {
		t.Fatalf("B falls back to %+v", got)
	}
}
