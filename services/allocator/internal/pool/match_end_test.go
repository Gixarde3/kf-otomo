package pool

import (
	"errors"
	"testing"
	"time"
)

// TestEveryEndOfAMatchAllocationOwesTheMatchmakerACallback is the outbox half of 03-matchmaker
// §7.4: a match allocation ended by its game server, the reaper, a restart or the clock is put in
// the outbox, which drains it to the Matchmaker by origin. Only a release is not, because the
// Matchmaker is the caller that released it and has nothing to be told.
func TestEveryEndOfAMatchAllocationOwesTheMatchmakerACallback(t *testing.T) {
	cases := []struct {
		reason string
		end    func(t *testing.T, p *Pool, allocationID string)
	}{
		{"ended", func(t *testing.T, p *Pool, allocationID string) {
			if err := p.Ended(t.Context(), serverAlpha, allocationID); err != nil {
				t.Fatalf("Ended: %v", err)
			}
		}},
		{"server_dead", func(t *testing.T, p *Pool, _ string) {
			if _, err := p.db.Exec(t.Context(), `
				UPDATE game_server SET last_heartbeat = now() - interval '1 minute' WHERE server_id = $1`, serverAlpha); err != nil {
				t.Fatal(err)
			}
			if _, err := p.ReapDead(t.Context(), 30*time.Second); err != nil {
				t.Fatalf("ReapDead: %v", err)
			}
		}},
		{"server_restarted", func(t *testing.T, p *Pool, _ string) {
			mustRegisterCapacity(t, p, serverAlpha, 8)
		}},
		{"expired", func(t *testing.T, p *Pool, allocationID string) {
			if _, err := p.db.Exec(t.Context(), `
				UPDATE allocation SET expires_at = now() - interval '1 minute' WHERE allocation_id = $1::text::uuid`, allocationID); err != nil {
				t.Fatal(err)
			}
			if _, err := p.ExpireReservations(t.Context()); err != nil {
				t.Fatalf("ExpireReservations: %v", err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.reason, func(t *testing.T) {
			p, db := newPool(t)
			mustRegisterCapacity(t, p, serverAlpha, 8)
			alloc, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4})
			if err != nil {
				t.Fatalf("ReserveMatch: %v", err)
			}

			tc.end(t, p, alloc.AllocationID)

			row := getAllocation(t, db, alloc.AllocationID)
			if !row.ended || row.endReason != tc.reason {
				t.Fatalf("allocation = %+v, want ended for %s", row, tc.reason)
			}
			if !row.callbackPending {
				t.Errorf("a match allocation ended for %s is not in the outbox; the Matchmaker would never be told", tc.reason)
			}
		})
	}
}

// TestMatchTicketTargetIsTheLiveAllocation: a ticket for a match is signed for the
// allocation it is live on and that allocation's server. Once the allocation has ended
// there is nothing to join, which is a different answer from a match the Allocator never
// held, and a party allocation is never mistaken for a match.
func TestMatchTicketTargetIsTheLiveAllocation(t *testing.T) {
	p, db := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)
	alloc, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4})
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}

	b, err := p.MatchTicketTarget(t.Context(), matchOne)
	allocationID, serverID := b.AllocationID, b.ServerID
	if err != nil || allocationID != alloc.AllocationID || serverID != serverAlpha {
		t.Fatalf("MatchTicketTarget = %q, %q, %v; want the live allocation on %s", allocationID, serverID, err, serverAlpha)
	}

	if _, err := p.MatchTicketTarget(t.Context(), matchTwo); !errors.Is(err, ErrNotFound) {
		t.Errorf("a match never held: err = %v, want ErrNotFound", err)
	}
	party := insertAllocation(t, db, serverAlpha, "reserved", []string{playerA})
	if _, err := p.MatchTicketTarget(t.Context(), party); !errors.Is(err, ErrNotFound) {
		t.Errorf("a party allocation's id: err = %v, want ErrNotFound", err)
	}
	if _, err := p.MatchTicketTarget(t.Context(), "not-a-uuid"); err == nil {
		t.Error("a match id that is not a UUID was accepted")
	}

	if err := p.Ended(t.Context(), serverAlpha, alloc.AllocationID); err != nil {
		t.Fatalf("Ended: %v", err)
	}
	if _, err := p.MatchTicketTarget(t.Context(), matchOne); !errors.Is(err, ErrAllocationEnded) {
		t.Errorf("an ended match: err = %v, want ErrAllocationEnded", err)
	}
}

// TestMatchAllocationAnswersWhatTheMatchHolds is what the Matchmaker's repair asks
// (03-matchmaker §7.4, R20): the live allocation while there is one, the newest it held once
// none is live, with its end reason, and ErrNotFound for a match the Allocator never held.
// A party allocation is never answered for a match.
func TestMatchAllocationAnswersWhatTheMatchHolds(t *testing.T) {
	p, db := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)

	if _, err := p.MatchAllocation(t.Context(), matchOne); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a match never held: err = %v, want ErrNotFound", err)
	}

	first, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4})
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	info, err := p.MatchAllocation(t.Context(), matchOne)
	if err != nil {
		t.Fatalf("MatchAllocation: %v", err)
	}
	if info.AllocationID != first.AllocationID || info.Status != "reserved" || info.ServerID != serverAlpha ||
		info.MatchID == nil || *info.MatchID != matchOne || info.EndReason != nil {
		t.Errorf("live = %+v, want the reservation on %s", info, serverAlpha)
	}

	if err := p.Release(t.Context(), first.AllocationID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	info, err = p.MatchAllocation(t.Context(), matchOne)
	if err != nil {
		t.Fatalf("MatchAllocation after release: %v", err)
	}
	if info.AllocationID != first.AllocationID || info.Status != "ended" || info.EndReason == nil || *info.EndReason != "released" {
		t.Errorf("released = %+v, want the same allocation ended for released", info)
	}

	// A second reservation for the same match after the first ended is live, and it is the
	// answer even though the ended one is still in the table.
	second, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4})
	if err != nil {
		t.Fatalf("ReserveMatch again: %v", err)
	}
	if _, err := db.Exec(t.Context(), `
		UPDATE allocation SET created_at = now() + interval '1 hour' WHERE allocation_id = $1::text::uuid`,
		first.AllocationID); err != nil {
		t.Fatal(err)
	}
	info, err = p.MatchAllocation(t.Context(), matchOne)
	if err != nil {
		t.Fatalf("MatchAllocation with two rows: %v", err)
	}
	if info.AllocationID != second.AllocationID {
		t.Errorf("answered %s, want the live allocation %s over a newer ended one", info.AllocationID, second.AllocationID)
	}

	party := insertAllocation(t, db, serverAlpha, "reserved", []string{playerA})
	if _, err := p.MatchAllocation(t.Context(), party); !errors.Is(err, ErrNotFound) {
		t.Errorf("a party allocation's id: err = %v, want ErrNotFound", err)
	}
	if _, err := p.MatchAllocation(t.Context(), "not-a-uuid"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a match id that is not a UUID: err = %v, want a validation error", err)
	}
}
