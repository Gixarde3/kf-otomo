package pool

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// Two match ids, distinct from the party fixtures. A match id is opaque to the
// Allocator, so nothing here may assume it knows what a match is beyond its uuid.
const (
	matchOne = "d1000000-0000-4000-8000-000000000001"
	matchTwo = "d2000000-0000-4000-8000-000000000002"
)

// TestValidateMatchRequest pins the wire rules without a database, so a rejection is
// attributed to the field the caller has to fix.
func TestValidateMatchRequest(t *testing.T) {
	if err := ValidateMatchRequest(matchOne, 4); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}

	cases := []struct {
		name  string
		id    string
		count int
		field string
	}{
		{"bad match id", "not-a-uuid", 4, "match_id"},
		{"no players", matchOne, 0, "player_count"},
		{"negative players", matchOne, -1, "player_count"},
		{"more than a server can hold", matchOne, 65, "player_count"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateMatchRequest(tc.id, tc.count)
			if err == nil {
				t.Fatalf("ValidateMatchRequest(%q, %d) accepted an invalid request", tc.id, tc.count)
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Errorf("error does not name %s: %v", tc.field, err)
			}
		})
	}
}

// TestReserveMatchTakesTheTransportItAskedFor is the reason the pool carries transports:
// a match that names photon must land on a room server even when a proxied server sorts
// first and is free.
func TestReserveMatchTakesTheTransportItAskedFor(t *testing.T) {
	p, db := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)
	if err := p.Register(t.Context(), testRoomServer()); err != nil {
		t.Fatalf("Register %q: %v", testRoomServer().ServerID, err)
	}

	alloc, created, err := p.ReserveMatch(t.Context(), MatchReservation{
		MatchID:     matchOne,
		PlayerCount: 4,
		Transport:   transport.Photon,
	})
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	if !created {
		t.Error("created = false, want true for a new match reservation")
	}
	if alloc.ServerID != "room-sg-1" {
		t.Fatalf("server_id = %q, want the only room server", alloc.ServerID)
	}
	if alloc.Transport != transport.Photon {
		t.Errorf("transport = %q, want %q", alloc.Transport, transport.Photon)
	}
	if alloc.Endpoint == nil {
		t.Fatal("endpoint is nil for a room server placement")
	}
	if alloc.Endpoint.Host != "sg.rooms.example.com" {
		t.Errorf("endpoint host = %q", alloc.Endpoint.Host)
	}
	if want := (transport.Ports{Master: 5055, Game: 5056, Name: 5058}); alloc.Endpoint.Ports != want {
		t.Errorf("endpoint ports = %+v, want %+v", alloc.Endpoint.Ports, want)
	}
	if alloc.Status != "reserved" {
		t.Errorf("status = %q, want reserved", alloc.Status)
	}

	var future bool
	if err := db.QueryRow(t.Context(),
		`SELECT expires_at > now() FROM allocation WHERE allocation_id = $1`,
		alloc.AllocationID).Scan(&future); err != nil {
		t.Fatalf("read expires_at: %v", err)
	}
	if !future {
		t.Error("expires_at is not in Postgres's future")
	}

	server := getServer(t, db, "room-sg-1")
	if server.state != "reserved" || server.allocationID != alloc.AllocationID {
		t.Errorf("room server = %+v, want reserved and pointed at the allocation", server)
	}
	if free := getServer(t, db, serverAlpha); free.state != "free" {
		t.Errorf("proxied server = %q, want it left free", free.state)
	}

	row := getAllocation(t, db, alloc.AllocationID)
	if row.callbackPending {
		t.Error("a live match allocation is already flagged for a callback")
	}
}

// TestReserveMatchIsIdempotentPerMatch is the match half of the party idempotency: the
// same match asking twice gets one allocation and one server.
func TestReserveMatchIsIdempotentPerMatch(t *testing.T) {
	p, db := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)
	mustRegisterCapacity(t, p, serverBeta, 8)

	first, created, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4})
	if err != nil || !created {
		t.Fatalf("ReserveMatch = (%v, %v), want a new allocation", err, created)
	}

	second, created, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if created {
		t.Error("created = true on a retry, want the existing allocation")
	}
	if second.AllocationID != first.AllocationID {
		t.Errorf("allocation = %q, want the first one %q", second.AllocationID, first.AllocationID)
	}
	if second.ServerID != first.ServerID {
		t.Errorf("server = %q, want the first one %q", second.ServerID, first.ServerID)
	}

	var count int
	if err := db.QueryRow(t.Context(),
		`SELECT count(*) FROM allocation WHERE match_id = $1::text::uuid`, matchOne).Scan(&count); err != nil {
		t.Fatalf("count allocations: %v", err)
	}
	if count != 1 {
		t.Errorf("allocation rows for the match = %d, want 1", count)
	}
	if free := getServer(t, db, serverBeta); free.state != "free" {
		t.Errorf("second server = %q, want the retry to take nothing", free.state)
	}
}

// TestReserveMatchConflictsOnADifferentRequest: one match is one server's worth of
// players on one transport, so a retry that disagrees about either must not overwrite the
// live hold.
func TestReserveMatchConflictsOnADifferentRequest(t *testing.T) {
	p, _ := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)
	if err := p.Register(t.Context(), testRoomServer()); err != nil {
		t.Fatalf("Register %q: %v", testRoomServer().ServerID, err)
	}

	if _, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4}); err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}

	cases := map[string]MatchReservation{
		"bigger":          {MatchID: matchOne, PlayerCount: 5},
		"other transport": {MatchID: matchOne, PlayerCount: 4, Transport: transport.Photon},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := p.ReserveMatch(t.Context(), req)
			if !errors.Is(err, ErrMatchConflict) {
				t.Fatalf("err = %v, want ErrMatchConflict", err)
			}
		})
	}
}

// TestReserveMatchRefusesAMatchBiggerThanEveryServer pins design/19 MA-1: capacity is the
// match size, so a server with four slots cannot take a five-player match, and the
// refusal leaves the server exactly as it was.
func TestReserveMatchRefusesAMatchBiggerThanEveryServer(t *testing.T) {
	p, db := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 4)

	_, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 5})
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("err = %v, want ErrNoCapacity", err)
	}
	if server := getServer(t, db, serverAlpha); server.state != "free" || server.allocationID != "" {
		t.Errorf("server = %+v, want it left free and unheld", server)
	}
}

// TestReserveMatchSkipsAServerPastItsHeartbeat is the staleness rule on the match path: a
// server that stopped heartbeating is not eligible even before the reaper's next tick has
// marked it dead, so the reservation cannot be handed a row nothing is listening on.
func TestReserveMatchSkipsAServerPastItsHeartbeat(t *testing.T) {
	p, db := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)
	if _, err := db.Exec(t.Context(),
		`UPDATE game_server SET last_heartbeat = now() - interval '1 hour' WHERE server_id = $1`,
		serverAlpha); err != nil {
		t.Fatalf("age the heartbeat: %v", err)
	}

	_, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4})
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("err = %v, want ErrNoCapacity for a stale server", err)
	}
	if server := getServer(t, db, serverAlpha); server.state != "free" {
		t.Errorf("server = %q, want it untouched", server.state)
	}
}

// TestConcurrentMatchReservationsTakeDistinctServers is the concurrency guarantee on the
// match path: two matches reserving at the same moment must not both be told about one
// server. Either both succeed on different servers, or the loser is refused — never both
// on the same row.
func TestConcurrentMatchReservationsTakeDistinctServers(t *testing.T) {
	p, _ := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)
	mustRegisterCapacity(t, p, serverBeta, 8)

	type result struct {
		match string
		alloc Allocation
		err   error
	}
	results := make([]result, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, matchID := range []string{matchOne, matchTwo} {
		wg.Add(1)
		go func(i int, matchID string) {
			defer wg.Done()
			<-start // both goroutines are through Begin together
			alloc, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchID, PlayerCount: 4})
			results[i] = result{match: matchID, alloc: alloc, err: err}
		}(i, matchID)
	}
	close(start)
	wg.Wait()

	for _, r := range results {
		if r.err != nil {
			t.Fatalf("match %q: %v, want two free servers to satisfy both", r.match, r.err)
		}
	}
	if results[0].alloc.ServerID == results[1].alloc.ServerID {
		t.Fatalf("both matches reserved server %q; one server cannot hold two matches", results[0].alloc.ServerID)
	}
}

// TestConcurrentMatchReservationsOnOneServerRefuseTheLoser is the scarce-pool half of the
// same guarantee: one free server, two matches, one reservation, and the other answered
// with no_capacity rather than a shared server.
func TestConcurrentMatchReservationsOnOneServerRefuseTheLoser(t *testing.T) {
	p, _ := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	servers := make([]string, 2)
	start := make(chan struct{})
	for i, matchID := range []string{matchOne, matchTwo} {
		wg.Add(1)
		go func(i int, matchID string) {
			defer wg.Done()
			<-start
			alloc, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchID, PlayerCount: 4})
			errs[i], servers[i] = err, alloc.ServerID
		}(i, matchID)
	}
	close(start)
	wg.Wait()

	ok, refused := 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
			if servers[i] != serverAlpha {
				t.Errorf("winner reserved %q, want %q", servers[i], serverAlpha)
			}
		case errors.Is(err, ErrNoCapacity):
			refused++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || refused != 1 {
		t.Fatalf("ok=%d refused=%d, want exactly one of each", ok, refused)
	}
}

// TestReleaseFreesTheServerAndIsIdempotent covers both halves of the release contract: the
// server comes back for the next match, and a retried DELETE after a lost response is a
// success rather than an error.
func TestReleaseFreesTheServerAndIsIdempotent(t *testing.T) {
	p, db := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)

	alloc, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4})
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}

	if err := p.Release(t.Context(), alloc.AllocationID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	row := getAllocation(t, db, alloc.AllocationID)
	if row.status != "ended" || row.endReason != "released" || !row.ended {
		t.Errorf("allocation = %+v, want ended/released with ended_at", row)
	}
	if row.callbackPending {
		t.Error("a released match allocation was put in the outbox; the Matchmaker released it itself")
	}
	if server := getServer(t, db, serverAlpha); server.state != "free" || server.allocationID != "" {
		t.Errorf("server = %+v, want free and unheld", server)
	}

	if err := p.Release(t.Context(), alloc.AllocationID); err != nil {
		t.Errorf("second Release: %v, want a no-op success", err)
	}

	// The point of releasing: the server takes the next match.
	next, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchTwo, PlayerCount: 8})
	if err != nil {
		t.Fatalf("ReserveMatch after release: %v", err)
	}
	if next.ServerID != serverAlpha {
		t.Errorf("server = %q, want the released one", next.ServerID)
	}
}

// TestReleaseOfPartyAllocationStillOwesSessionACallback keeps the origin split honest in
// both directions: a party allocation released early must still reach Session's outbox,
// because a party waiting on a launch would otherwise never be told.
func TestReleaseOfPartyAllocationStillOwesSessionACallback(t *testing.T) {
	p, db := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)
	allocID := insertAllocation(t, db, serverAlpha, "reserved", []string{playerA})
	assignServer(t, db, serverAlpha, allocID, "reserved")

	if err := p.Release(t.Context(), allocID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	row := getAllocation(t, db, allocID)
	if !row.callbackPending {
		t.Error("a released party allocation was not flagged for Session")
	}
}

// TestReleaseRefusesAnUnknownOrMalformedId keeps the two failures apart: a UUID that names
// nothing is not found, and a non-UUID never reaches Postgres.
func TestReleaseRefusesAnUnknownOrMalformedId(t *testing.T) {
	p, _ := newPool(t)

	if err := p.Release(t.Context(), "0b7e0000-0000-4000-8000-00000000dead"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown id: err = %v, want ErrNotFound", err)
	}
	if err := p.Release(t.Context(), "not-a-uuid"); err == nil {
		t.Error("Release accepted a non-UUID")
	}
}

// TestMatchAllocationHeartbeatsAndEnds proves the game-server routes work on a match row:
// a row with no party and no player ids still answers a heartbeat with the hold it is on
// and is still ended by the server's report.
func TestMatchAllocationHeartbeatsAndEnds(t *testing.T) {
	p, db := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)

	alloc, _, err := p.ReserveMatch(t.Context(), MatchReservation{MatchID: matchOne, PlayerCount: 4})
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}

	assignment, err := p.Heartbeat(t.Context(), serverAlpha, 0)
	if err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if assignment == nil || assignment.AllocationID != alloc.AllocationID {
		t.Fatalf("assignment = %+v, want the match's allocation", assignment)
	}

	if err := p.Ended(t.Context(), serverAlpha, alloc.AllocationID); err != nil {
		t.Fatalf("Ended: %v", err)
	}
	row := getAllocation(t, db, alloc.AllocationID)
	if row.status != "ended" || row.endReason != "ended" {
		t.Errorf("allocation = %+v, want ended/ended", row)
	}
	if !row.callbackPending {
		t.Error("an ended match allocation is not in the outbox the Matchmaker is told from")
	}
	if server := getServer(t, db, serverAlpha); server.state != "free" || server.allocationID != "" {
		t.Errorf("server = %+v, want free", server)
	}
}

// TestHeartbeatCarriesTheMatchID: the game server reports a finished match to Economy under the
// Matchmaker's match id, and the heartbeat's allocation is the only place it can learn it. A party
// allocation has none, and says so by omitting the field.
func TestHeartbeatCarriesTheMatchID(t *testing.T) {
	p, _ := newPool(t)
	mustRegisterCapacity(t, p, serverAlpha, 8)
	mustRegisterCapacity(t, p, serverBeta, 8)
	ctx := t.Context()

	alloc, _, err := p.ReserveMatch(ctx, MatchReservation{MatchID: matchOne, PlayerCount: 4})
	if err != nil {
		t.Fatalf("ReserveMatch: %v", err)
	}
	got, err := p.Heartbeat(ctx, alloc.ServerID, 0)
	if err != nil || got == nil {
		t.Fatalf("Heartbeat = (%+v, %v), want the reserved allocation", got, err)
	}
	if got.MatchID == nil || *got.MatchID != matchOne {
		t.Errorf("heartbeat match_id = %v, want %q", got.MatchID, matchOne)
	}

	other := serverAlpha
	if alloc.ServerID == serverAlpha {
		other = serverBeta
	}
	if _, _, err := p.Allocate(ctx, partyOne, "", []string{playerA}); err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	got, err = p.Heartbeat(ctx, other, 0)
	if err != nil || got == nil {
		t.Fatalf("Heartbeat = (%+v, %v), want the party allocation", got, err)
	}
	if got.MatchID != nil {
		t.Errorf("a party allocation reports match_id %q, want none", *got.MatchID)
	}
}
