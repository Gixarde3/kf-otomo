package formation

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
)

// fakeReservations is the Allocator as the Placer sees it: the answers a test names, and a record
// of what was asked and what was handed back.
type fakeReservations struct {
	result     allocation.Reservation
	err        error
	releaseErr error

	requests []allocation.Request
	released []string
}

func (f *fakeReservations) Reserve(ctx context.Context, req allocation.Request) (allocation.Reservation, error) {
	f.requests = append(f.requests, req)
	if f.err != nil {
		return allocation.Reservation{}, f.err
	}
	return f.result, nil
}

func (f *fakeReservations) Release(ctx context.Context, allocationID string) error {
	f.released = append(f.released, allocationID)
	return f.releaseErr
}

// descriptor returns the object a photon placement answers with, as the client would keep it.
func photonDescriptor(t *testing.T) json.RawMessage {
	t.Helper()
	return json.RawMessage(`{"transport":"photon","region":"eu-1","host":"rooms.eu.example","ports":{"master":5055,"game":5056,"name":5058},"proxied":false}`)
}

// A match of two parties of four asks the Allocator for an eight-player server — not for two
// parties and not for zero players because no roster named anybody — and the descriptor comes back
// as the match's placement, verbatim. The transport asked for is the request's: the pool's.
func TestPlacerReservesTheWholeMatch(t *testing.T) {
	descriptor := photonDescriptor(t)
	allocator := &fakeReservations{result: allocation.Reservation{
		AllocationID:   uuid.New().String(),
		ServerID:       "room-eu-1",
		Status:         "reserved",
		DescriptorJSON: descriptor,
		Descriptor: allocation.Descriptor{
			Transport: "photon", Region: "eu-1", Host: "rooms.eu.example",
			Ports: &allocation.Ports{Master: 5055, Game: 5056, Name: 5058},
		},
	}}
	placer := Placer{Allocator: allocator, Region: "default", Logger: quietLogger()}

	matchID := uuid.New().String()
	placement, err := placer.Reserve(context.Background(), ReserveRequest{
		MatchID:   matchID,
		Transport: "photon",
		Parties: []Party{
			{PartyID: uuid.New().String(), PartySize: 4},
			{PartyID: uuid.New().String(), PartySize: 4},
		},
	})
	if err != nil {
		t.Fatalf("Placer.Reserve: %v", err)
	}

	if len(allocator.requests) != 1 {
		t.Fatalf("requests = %d, want one reservation for the whole match", len(allocator.requests))
	}
	req := allocator.requests[0]
	if req.MatchID != matchID || req.PlayerCount != 8 || req.Transport != "photon" {
		t.Fatalf("request = %+v, want match %s, 8 players, player transport photon", req, matchID)
	}
	if placement.AllocationID != allocator.result.AllocationID {
		t.Fatalf("allocation = %q, want %q", placement.AllocationID, allocator.result.AllocationID)
	}
	if placement.Transport != "photon" || placement.Region != "eu-1" {
		t.Fatalf("placement = %+v, want the descriptor's photon in eu-1", placement)
	}
	if string(placement.Descriptor) != string(descriptor) {
		t.Fatalf("descriptor = %s, want it verbatim: %s", placement.Descriptor, descriptor)
	}
	if len(allocator.released) != 0 {
		t.Fatalf("a successful reserve released %v", allocator.released)
	}
}

// The Allocator's region wins when it names one; the configured region is the fallback for a
// deployment that stamps none, because match.region is NOT NULL and "unknown" is not a region.
func TestPlacerFallsBackToTheConfiguredRegion(t *testing.T) {
	descriptor := json.RawMessage(`{"transport":"otomo-udp","endpoint":{"address":"proxy.example","port":27000},"proxied":true}`)
	allocator := &fakeReservations{result: allocation.Reservation{
		AllocationID: uuid.New().String(), DescriptorJSON: descriptor,
		Descriptor: allocation.Descriptor{Transport: "otomo-udp"},
	}}
	placer := Placer{Allocator: allocator, Region: "eu-1", Logger: quietLogger()}

	placement, err := placer.Reserve(context.Background(), ReserveRequest{
		MatchID: uuid.New().String(),
		Parties: []Party{{PartySize: 2}, {PartySize: 2}},
	})
	if err != nil {
		t.Fatalf("Placer.Reserve: %v", err)
	}
	if placement.Region != "eu-1" {
		t.Fatalf("region = %q, want the configured eu-1", placement.Region)
	}
	if placement.Transport != "otomo-udp" {
		t.Fatalf("transport = %q, want otomo-udp", placement.Transport)
	}
}

// A descriptor that names no transport cannot be given to a client, and match.transport is NOT
// NULL: the reservation is refused rather than written as a match nobody can join. The worker
// releases it on the way out, so the server is not held.
func TestPlacerRefusesADescriptorWithNoTransport(t *testing.T) {
	allocator := &fakeReservations{result: allocation.Reservation{
		AllocationID:   uuid.New().String(),
		DescriptorJSON: json.RawMessage(`{"region":"eu-1"}`),
	}}
	placer := Placer{Allocator: allocator, Region: "eu-1", Logger: quietLogger()}

	if _, err := placer.Reserve(context.Background(), ReserveRequest{
		MatchID: uuid.New().String(),
		Parties: []Party{{PartySize: 2}, {PartySize: 2}},
	}); err == nil {
		t.Fatal("Placer.Reserve accepted a descriptor with no transport")
	}
}

// The failure a caller decides on survives the wrap: the worker logs a no_capacity differently
// from a refusal, and an operator retries the first and not the second.
func TestPlacerKeepsTheAllocatorsClassification(t *testing.T) {
	allocator := &fakeReservations{err: &allocation.NoCapacityError{Detail: "no_capacity: pool is full"}}
	placer := Placer{Allocator: allocator, Logger: quietLogger()}

	_, err := placer.Reserve(context.Background(), ReserveRequest{
		MatchID: uuid.New().String(),
		Parties: []Party{{PartySize: 2}, {PartySize: 2}},
	})
	if !errors.Is(err, allocation.ErrNoCapacity) {
		t.Fatalf("error = %v, want it to match ErrNoCapacity", err)
	}
}

// Releasing is best-effort: it answers nothing, so a failed release cannot become the reason a
// match was not formed — the caller has already decided that. It is logged, and an empty id is not
// a request at all.
func TestPlacerReleasesBestEffort(t *testing.T) {
	allocator := &fakeReservations{releaseErr: errors.New("connection refused")}
	placer := Placer{Allocator: allocator, Logger: quietLogger()}

	id := uuid.New().String()
	placer.Release(context.Background(), id)
	if len(allocator.released) != 1 || allocator.released[0] != id {
		t.Fatalf("released = %v, want [%s]", allocator.released, id)
	}

	placer.Release(context.Background(), "")
	if len(allocator.released) != 1 {
		t.Fatalf("released = %v, want no request for an empty allocation id", allocator.released)
	}
}
