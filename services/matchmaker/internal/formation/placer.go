package formation

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// Reservations is the Allocator as formation needs it: hold one server for a whole match, and
// give one back when the match will not be written.
//
// It is an interface for the same reason Placement is: a worker test watches what formation asks
// for without a second process, and *allocation.Client stays behind it. The two methods are one
// concern — the lifetime of a hold — which is why they are one interface and not two.
type Reservations interface {
	Reserve(ctx context.Context, req allocation.Request) (allocation.Reservation, error)
	Release(ctx context.Context, allocationID string) error
}

// Placer is the Placement this service ships: the Allocator's match reservation, called for the
// whole match and answered with the descriptor a client connects with.
//
// It replaces Unplaced, and the difference is the whole point of the ticket: a match formed under
// a Placer is written active, with an allocation id and a descriptor, and is playable. A match
// formed under Unplaced is written reserving and is not.
type Placer struct {
	// Allocator is the client. It is required: a Placer with no client would report a match as
	// placed when nothing is held, which is the state this type exists to end.
	Allocator Reservations
	// Region is what the match records when the Allocator's descriptor names no region of its own.
	// A deployment that stamps a region answers with it, and that value wins: the Allocator knows
	// which pool it took a server from.
	Region string
	Logger *slog.Logger
}

// Reserve holds a server for the whole match. It is one call for the match, never one per party:
// two per-party calls can land on two servers and split one match between them (design/19 D-M4).
// The transport asked for is the request's, which is the match's pool's (§8.1); empty means the
// Allocator's default, otomo-udp.
func (p Placer) Reserve(ctx context.Context, req ReserveRequest) (store.Placement, error) {
	areq := allocation.Request{
		MatchID:     req.MatchID,
		PlayerCount: req.PlayerCount(),
		Transport:   req.Transport,
		Region:      req.Region,
	}
	// A peer-hosted match names who may host: every rostered player (design 31 §2). The
	// Allocator picks one and the descriptor names it, so every client learns its role from
	// the one descriptor they all receive.
	if req.Transport == P2PHostTransport {
		areq.HostCandidates = req.Players()
		// The Allocator gives a tie to the party leader. The candidates carry no host profile yet,
		// so every one of them ties, and without a leader the lowest player id hosted every match.
		areq.LeaderID = req.LeaderID()
	}
	reservation, err := p.Allocator.Reserve(ctx, areq)
	if err != nil {
		return store.Placement{}, fmt.Errorf("reserve a server for match %s: %w", req.MatchID, err)
	}

	transport := reservation.Descriptor.Transport
	if transport == "" {
		// A descriptor that names no transport cannot be handed to a client, and the match's
		// transport column is NOT NULL: this is a contract break, not a match to write.
		return store.Placement{}, fmt.Errorf("reserve a server for match %s: the allocator's descriptor names no transport", req.MatchID)
	}
	region := reservation.Descriptor.Region
	if region == "" {
		region = p.Region
	}
	if region == "" {
		return store.Placement{}, fmt.Errorf("reserve a server for match %s: neither the descriptor nor MATCHMAKER_REGION names a region", req.MatchID)
	}

	return store.Placement{
		AllocationID: reservation.AllocationID,
		Transport:    transport,
		Region:       region,
		Descriptor:   reservation.DescriptorJSON,
	}, nil
}

// Release hands a reservation back and never fails the caller.
//
// It answers nothing on purpose. Its only caller is a formation that is already returning an
// error — a lost claim, a database error — and an error from here would compete with the reason
// the match was not formed. The failure is logged with the allocation id, because that is what an
// operator needs to find the server: the reservation also expires on its own, so a release this
// service could not deliver costs capacity for one reservation lifetime, not forever.
func (p Placer) Release(ctx context.Context, allocationID string) {
	if allocationID == "" {
		return
	}
	if err := p.Allocator.Release(ctx, allocationID); err != nil {
		p.logger().Warn("cannot release a match's reserved server; the reservation expires on its own",
			slog.String("allocation_id", allocationID), slog.Any("error", err))
	}
}

func (p Placer) logger() *slog.Logger {
	if p.Logger == nil {
		return slog.Default()
	}
	return p.Logger
}

// P2PHostTransport is the peer-hosted transport's wire name (design 31).
const P2PHostTransport = "p2p_host"
