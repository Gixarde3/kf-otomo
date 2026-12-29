package formation

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
)

// A p2p_host pool's match names every rostered player as a host candidate, and the descriptor
// (with the room and its host) is the match's placement verbatim; other transports name none.
func TestPlacerNamesHostCandidatesForP2P(t *testing.T) {
	desc := json.RawMessage(`{"transport":"p2p_host","region":"default","endpoint":{"address":"play.example.com","port":27000},"room":"room-0123456789abcdef0123456789abcdef","host_player_id":"p1","proxied":true}`)
	allocator := &fakeReservations{result: allocation.Reservation{
		AllocationID: uuid.New().String(), ServerID: "room-0123456789abcdef0123456789abcdef", DescriptorJSON: desc,
		Descriptor: allocation.Descriptor{Transport: "p2p_host", Region: "default"},
	}}
	placer := Placer{Allocator: allocator, Region: "default", Logger: quietLogger()}
	req := ReserveRequest{MatchID: uuid.New().String(), Transport: "p2p_host", Parties: []Party{
		{PartyID: "a", PartySize: 2, PlayerIDs: []string{"p1", "p2"}},
		{PartyID: "b", PartySize: 1, PlayerIDs: []string{"p3"}},
	}}
	got, err := placer.Reserve(context.Background(), req)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if !slices.Equal(allocator.requests[0].HostCandidates, []string{"p1", "p2", "p3"}) {
		t.Fatalf("candidates = %v", allocator.requests[0].HostCandidates)
	}
	if string(got.Descriptor) != string(desc) || got.Transport != "p2p_host" {
		t.Fatalf("placement = %+v", got)
	}

	req.Transport = "otomo-udp"
	allocator.result.Descriptor.Transport = "otomo-udp"
	if _, err := placer.Reserve(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(allocator.requests[1].HostCandidates) != 0 {
		t.Fatalf("otomo-udp sent candidates %v", allocator.requests[1].HostCandidates)
	}
}

// A peer-hosted match names its first party's leader, who wins the Allocator's host tie: the
// candidates carry no host profile, so without it the lowest player id hosted every match. Other
// transports name no leader.
func TestPlacerNamesTheLeaderForP2P(t *testing.T) {
	allocator := &fakeReservations{result: allocation.Reservation{
		AllocationID: uuid.New().String(), DescriptorJSON: json.RawMessage(`{"transport":"p2p_host","region":"default"}`),
		Descriptor: allocation.Descriptor{Transport: "p2p_host", Region: "default"},
	}}
	placer := Placer{Allocator: allocator, Region: "default", Logger: quietLogger()}
	req := ReserveRequest{MatchID: uuid.New().String(), Transport: "p2p_host", Parties: []Party{
		{PartyID: "a", PartySize: 2, PlayerIDs: []string{"p1", "p2"}, LeaderID: "p2"},
		{PartyID: "b", PartySize: 1, PlayerIDs: []string{"p3"}, LeaderID: "p3"},
	}}
	if _, err := placer.Reserve(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if allocator.requests[0].LeaderID != "p2" {
		t.Fatalf("leader = %q, want the first party's leader p2", allocator.requests[0].LeaderID)
	}

	req.Parties[0].LeaderID = ""
	if _, err := placer.Reserve(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if allocator.requests[1].LeaderID != "p3" {
		t.Fatalf("leader = %q, want the next party's leader when the first names none", allocator.requests[1].LeaderID)
	}

	req.Transport = "otomo-udp"
	allocator.result.Descriptor.Transport = "otomo-udp"
	if _, err := placer.Reserve(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if allocator.requests[2].LeaderID != "" {
		t.Fatalf("otomo-udp sent leader %q", allocator.requests[2].LeaderID)
	}
}
