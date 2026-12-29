package store_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

// originEconomy records ObserveOrigin calls (and Observe, which a formed match must not use).
type originEconomy struct {
	mu    sync.Mutex
	calls []string
}

func (o *originEconomy) Observe(_ context.Context, matchID string, players []string, _ time.Time, _ string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "observe "+matchID)
	return nil
}

func (o *originEconomy) ObserveOrigin(_ context.Context, matchID string, players []string, _ time.Time, source, origin, host string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "origin "+matchID+" "+source+" "+origin+" "+host+" players="+itoa(len(players)))
	return nil
}

func itoa(n int) string { return string(rune('0' + n)) }

// TestEndOfAFormedP2PMatchIsClaimedWithOriginAndHost: nobody registers a match this service formed,
// so its end records it from the formed roster, and the claim names p2p_host and the host the
// descriptor placed (economy pays a peer-hosted match only by the developer's p2p_host policy).
func TestEndOfAFormedP2PMatchIsClaimedWithOriginAndHost(t *testing.T) {
	db, ctx := testdb.Open(t)
	for _, table := range []string{"match", "match_record"} {
		if _, err := db.Pool.Exec(ctx, `DELETE FROM `+table+` WHERE match_id = '018f4a3e-1c2d-7abc-8def-00000000c001'::uuid`); err != nil {
			t.Fatalf("clear %s: %v", table, err)
		}
	}
	const (
		match = "018f4a3e-1c2d-7abc-8def-00000000c001"
		host  = "018f4a3e-1c2d-7abc-8def-00000000c0a1"
		peer  = "018f4a3e-1c2d-7abc-8def-00000000c0a2"
		party = "018f4a3e-1c2d-7abc-8def-00000000c0f1"
	)
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO match (match_id, pool_id, settings_key, status, player_count, transport, region, descriptor)
		VALUES ($1::uuid, 'duo', 'k', 'reserving', 2, 'p2p_host', 'default', $2::jsonb)`,
		match, `{"transport":"p2p_host","room":"room-1","host_player_id":"`+host+`"}`); err != nil {
		t.Fatalf("formed match: %v", err)
	}
	for _, p := range []string{host, peer} {
		if _, err := db.Pool.Exec(ctx, `INSERT INTO match_player (match_id, party_id, player_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`, match, party, p); err != nil {
			t.Fatalf("roster: %v", err)
		}
	}
	econ := &originEconomy{}
	m := store.NewMatches(db, econ)
	res, err := m.End(ctx, match)
	if err != nil || len(res.Players) != 2 || res.AlreadyEnded {
		t.Fatalf("End = %+v, %v", res, err)
	}
	if n, err := m.ClaimPending(ctx, 50); err != nil || n < 1 {
		t.Fatalf("ClaimPending = %d, %v", n, err)
	}
	want := "origin " + match + " matchmaker p2p_host " + host + " players=2"
	found := false
	for _, c := range econ.calls {
		if c == want {
			found = true
		}
		if strings.Contains(c, match) && c != want {
			t.Fatalf("claim for the formed match = %q, want %q", c, want)
		}
	}
	if !found {
		t.Fatalf("economy calls = %v, want [%s]", econ.calls, want)
	}
	if _, err := store.NewMatches(db, econ).End(ctx, "018f4a3e-1c2d-7abc-8def-00000000ffff"); err != store.ErrMatchNotFound {
		t.Fatalf("a match neither registered nor formed: %v, want ErrMatchNotFound", err)
	}
}
