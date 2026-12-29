package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// recordRoster records the match's roster as the matchmaker does at match end, so the match
// is due.
func (m *p2pMatch) recordRoster(t *testing.T) {
	t.Helper()
	for _, p := range []uuid.UUID{m.host, m.peer} {
		if err := m.e.db.ObserveMatch(m.e.ctx, store.MatchClaim{MatchID: m.match, PlayerID: p, Source: "test", Origin: "p2p_host", HostPlayer: m.host}); err != nil {
			t.Fatalf("ObserveMatch: %v", err)
		}
	}
}

// TestP2PSettlementSkipsAMatchAnotherCopyHolds: while another copy holds the match's lock, a
// second copy pays nothing and answers ErrP2PSettling; once the holder ends, even killed
// without finishing, the match is settled once, and a copy that comes after answers
// ErrP2PSettled (design/38-replica-audit.md).
func TestP2PSettlementSkipsAMatchAnotherCopyHolds(t *testing.T) {
	m := newP2PMatch(t, "players")
	m.report(t, m.peer, "peer", pickup("k1", "a", 2))
	m.recordRoster(t)
	set := loadSet(t, "players")()

	other, err := m.e.db.Pool.Begin(m.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(context.Background()) }()
	var locked bool
	if err := other.QueryRow(m.e.ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0::bigint))`,
		"p2p_settle:"+m.match.String()).Scan(&locked); err != nil || !locked {
		t.Fatalf("hold the match lock: locked=%v err=%v", locked, err)
	}
	if _, err := m.e.ledger.SettleP2P(m.e.ctx, set, m.match); !errors.Is(err, store.ErrP2PSettling) {
		t.Fatalf("SettleP2P while held = %v, want ErrP2PSettling", err)
	}
	if got := m.e.held(t, m.peer, "essence_a"); got != 0 {
		t.Fatalf("a copy without the lock paid %d", got)
	}

	_ = other.Rollback(m.e.ctx) // the holder dies without settling
	if _, err := m.e.ledger.SettleP2P(m.e.ctx, set, m.match); err != nil {
		t.Fatalf("SettleP2P after the holder ended: %v", err)
	}
	if got := m.e.held(t, m.peer, "essence_a"); got != 2 {
		t.Fatalf("peer essence_a = %d, want 2", got)
	}
	if _, err := m.e.ledger.SettleP2P(m.e.ctx, set, m.match); !errors.Is(err, store.ErrP2PSettled) {
		t.Fatalf("SettleP2P of a settled match = %v, want ErrP2PSettled", err)
	}
}

// TestP2PSettlementByCopiesAtOnce: several copies settle the same due match at once. One
// does; the others are told another copy has it; the player is paid once.
func TestP2PSettlementByCopiesAtOnce(t *testing.T) {
	m := newP2PMatch(t, "players")
	m.report(t, m.peer, "peer", pickup("k1", "a", 2))
	m.recordRoster(t)
	set := loadSet(t, "players")()

	const copies = 4
	var wg sync.WaitGroup
	errs := make([]error, copies)
	for i := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = m.e.ledger.SettleP2P(m.e.ctx, set, m.match)
		}()
	}
	wg.Wait()
	settled := 0
	for i, err := range errs {
		switch {
		case err == nil:
			settled++
		case errors.Is(err, store.ErrP2PSettling), errors.Is(err, store.ErrP2PSettled):
		default:
			t.Fatalf("copy %d: %v", i, err)
		}
	}
	if settled != 1 {
		t.Fatalf("%d copies settled the match, want 1", settled)
	}
	if got := m.e.held(t, m.peer, "essence_a"); got != 2 {
		t.Fatalf("peer essence_a = %d, want 2", got)
	}
}
