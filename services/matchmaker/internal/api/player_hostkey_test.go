package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
)

// hostTickets is a TicketMinter that also mints host claims, answering a scripted refusal.
type hostTickets struct {
	fakeTickets
	keys    []string
	refusal *allocation.RefusedError
}

func (h *hostTickets) TicketWithKey(ctx context.Context, matchID, playerID, hostKey string) (allocation.Ticket, error) {
	h.keys = append(h.keys, hostKey)
	if h.refusal != nil {
		return allocation.Ticket{}, h.refusal
	}
	return h.Ticket(ctx, matchID, playerID)
}

// The host of a p2p_host match sends host_key on the ticket route (docs/p2p-wire-contract.md
// §3.2); the Allocator's refusals reach the client as the contract's codes.
func TestTicketRouteHostKey(t *testing.T) {
	q := newPlayerQueue(t)
	leader := uuid.New().String()
	roster := partyOf(leader)
	tickets := &hostTickets{}
	deps := PlayerDeps{Queue: q, Roster: fakeRoster{roster.PartyID: roster}, Rules: testPools, Tickets: tickets}
	if status, body, _ := playerCall(t, Enqueue(deps), http.MethodPost, matchURL(roster.PartyID), laneBody(), leader); status != http.StatusCreated {
		t.Fatalf("enqueue: %d %v", status, body)
	}
	formMatchFor(t, q, roster.PartyID, roster.Players...)

	status, got, _ := playerCall(t, MatchTicket(deps), http.MethodPost, PlayerTicketPath, `{"host_key":"KEY"}`, leader)
	if status != http.StatusOK || len(tickets.keys) != 1 || tickets.keys[0] != "KEY" {
		t.Fatalf("host ticket: %d %v keys %v", status, got, tickets.keys)
	}
	for code, want := range map[string]int{
		"not_host": http.StatusForbidden, "host_key_required": http.StatusConflict,
		"not_p2p": http.StatusConflict, "invalid_request": http.StatusBadRequest,
	} {
		tickets.refusal = &allocation.RefusedError{Status: want, Code: code}
		status, got, _ := playerCall(t, MatchTicket(deps), http.MethodPost, PlayerTicketPath, `{"host_key":"KEY"}`, leader)
		if status != want || got["error"].(map[string]any)["code"] != code {
			t.Errorf("%s: %d %v", code, status, got)
		}
	}
	// A body with anything else is still refused.
	if status, _, _ := playerCall(t, MatchTicket(deps), http.MethodPost, PlayerTicketPath, `{"party_id":"x"}`, leader); status != http.StatusBadRequest {
		t.Errorf("unknown field: %d", status)
	}
}
