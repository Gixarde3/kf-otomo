// The match half of the allocation path: reserving one server for a whole match, and
// handing a reservation back.
//
// A party allocation (allocations.go) holds a server for one party; a match allocation
// holds one for several parties at once. They share the pool, the eligibility rule and
// the descriptor, and differ only in what identifies the hold: party_id for the first,
// match_id for the second. The gap is real and named in design/19 §7 (D-M4) and MA-2:
// reserving per party would let two calls land on two servers and split one match
// between them, because a server holds a match.
//
// Everything here is a database decision, not an in-process one. Two Allocator
// instances share the table, so the reservation is FOR UPDATE SKIP LOCKED and the live
// match is a partial unique index; neither guarantee survives if it is kept in memory.
package pool

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// ErrMatchConflict means the match already holds a live allocation for a different
// size or transport. A match is one server's worth of players, so a second request that
// disagrees about either is a client bug and must not overwrite the hold the first
// players are using.
var ErrMatchConflict = errors.New("match has a live allocation with a different size or transport")

// maxMatchSize is the largest match the schema and the wire contract allow. It is the
// largest capacity a game server may register (game_server.capacity CHECK), because
// design/19 MA-1 makes a server's capacity its match size.
const maxMatchSize = 64

// MatchReservation is a request to hold a server for one match, already validated.
//
// PlayerCount is the number of players the caller is about to put on the server: the
// matcher knows its parties and their sizes before it can name the players, and
// capacity is checked against this count (MA-1). Transport is the transport the match
// is to be played on: a pool can hold proxied servers and room servers side by side,
// and a match that wants a room server must not land on a proxied one. An empty
// Transport means otomo-udp, the same default a registration and a descriptor use.
type MatchReservation struct {
	MatchID     string
	PlayerCount int
	Transport   string
	// Host is the peer-hosted half: candidates, policy and fallback. Used only when
	// Transport is p2p_host.
	Host HostRequest
	// Region is where the match is played: the proxy it is bound to is one of that
	// region's. Empty is the Allocator's own region (ALLOCATOR_REGION), the only one the
	// wire can ask for today; it is here for region-aware matchmaking (design/39 §3.6).
	Region string
}

// accepts reports whether a live allocation on a server of transport t satisfies the
// request: the transport asked for, or its fallback when one was named.
func (m MatchReservation) accepts(t string) bool {
	return t == m.transportName() || (m.Host.Fallback != "" && t == m.Host.Fallback)
}

// transportName returns the name to match a server record against.
func (m MatchReservation) transportName() string {
	if m.Transport == "" {
		return transport.UDP
	}
	return m.Transport
}

// ValidateMatchID checks that a match id is a UUID.
//
// The Allocator does not own a match — the Matchmaker does — so match_id is opaque,
// like party_id. It is still a uuid in the schema, because the unique index on live
// matches is what makes the request idempotent and a text key would make two spellings
// of one id two matches.
func ValidateMatchID(matchID string) error {
	if !uuidPattern.MatchString(matchID) {
		return fmt.Errorf("match_id %q is not a UUID", matchID)
	}
	return nil
}

// ValidateMatchRequest checks a match reservation against the wire contract. It is
// exported so the api layer answers 400 naming the field, and the store re-checks so a
// direct caller cannot skip it.
//
// The transport name is not checked here: the set of transports is code (internal/
// transport), and only the api layer holds this deployment's registry. The api layer
// refuses a name this build does not serve before the store is called.
func ValidateMatchRequest(matchID string, playerCount int) error {
	if err := ValidateMatchID(matchID); err != nil {
		return err
	}
	if playerCount < 1 || playerCount > maxMatchSize {
		return fmt.Errorf("player_count %d must be between 1 and %d", playerCount, maxMatchSize)
	}
	return nil
}

// ReserveMatch reserves a server for a match, or returns the match's existing live
// allocation when the request is an idempotent retry.
//
// created reports which happened, so the api layer can answer 201 or 200. The shape is
// deliberately the same as Allocate: an advisory lock per match serialises retries, the
// free-server pick is FOR UPDATE SKIP LOCKED so two matches never take one server, and
// the 23505 retry is the backstop for a retry that slips past the lock.
//
// The reservation holds the server for the same ReservationTTL a party launch gets: a
// match is placed before its players are told where to go, so it is a hold until they
// connect, not an assignment.
func (p *Pool) ReserveMatch(ctx context.Context, req MatchReservation) (Allocation, bool, error) {
	if err := ValidateMatchRequest(req.MatchID, req.PlayerCount); err != nil {
		return Allocation{}, false, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		alloc, created, err := p.reserveMatch(ctx, req)
		if err == nil {
			return alloc, created, nil
		}
		if !isLiveMatchConflict(err) {
			return Allocation{}, false, err
		}
	}
	return Allocation{}, false, fmt.Errorf("reserve a match for %q: lost the live-match race twice", req.MatchID)
}

// reserveMatch runs one reservation attempt in its own transaction. A 23505 on the live
// match index is returned unchanged so ReserveMatch can recognise it and retry; every
// other error is wrapped with the context needed to debug it.
func (p *Pool) reserveMatch(ctx context.Context, req MatchReservation) (Allocation, bool, error) {
	transportName := req.transportName()

	tx, err := p.db.Begin(ctx)
	if err != nil {
		return Allocation{}, false, fmt.Errorf("begin match reservation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialise requests for one match before looking at anything, for the same reason
	// Allocate does for a party: concurrent retries would otherwise all see "no live
	// allocation", and the losers would report no_capacity instead of the winner's
	// match. Different matches still reserve in parallel.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, req.MatchID); err != nil {
		return Allocation{}, false, fmt.Errorf("lock match %q: %w", req.MatchID, err)
	}

	existing, onServer, existingCount, err := liveMatch(ctx, tx, req.MatchID)
	switch {
	case err == nil:
		if existingCount != req.PlayerCount || !req.accepts(onServer.transport) {
			return Allocation{}, false, ErrMatchConflict
		}
		// The committed allocation already satisfies the request. The deferred
		// rollback is the cleanest exit: there is nothing to write.
		existing.Transport = onServer.transport
		existing.Endpoint = onServer.endpoint()
		existing.Proxy = onServer.proxy.ref()
		return existing, false, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return Allocation{}, false, err
	}

	// A peer-hosted match creates its room instead of picking a server. When no candidate
	// may host or the relay is full, a named fallback is reserved in this same transaction
	// (nothing was written yet); without one the refusal stands.
	if transportName == transport.P2PHost {
		alloc, err := p.reserveRoom(ctx, tx, roomRequest{matchID: req.MatchID, playerCount: req.PlayerCount, host: req.Host, region: req.Region})
		switch {
		case err == nil:
			if err := tx.Commit(ctx); err != nil {
				return Allocation{}, false, fmt.Errorf("commit room reservation for %q: %w", req.MatchID, err)
			}
			return alloc, true, nil
		case req.Host.Fallback != "" && (errors.Is(err, ErrNoHost) || errors.Is(err, ErrNoCapacity)):
			transportName = req.Host.Fallback
		default:
			return Allocation{}, false, err
		}
	}

	// The same eligibility rule the party path uses — free, big enough, and alive within
	// the heartbeat timeout — plus the transport the caller asked for. A server that has
	// stopped heartbeating is not eligible even before the reaper has marked it dead,
	// which is what keeps a stale row from being handed out between two ticks.
	//
	// The transport columns come back with the row because the descriptor has to
	// describe the record this transaction reserved.
	var serverID string
	var picked targetRow
	err = tx.QueryRow(ctx, `
		SELECT server_id, transport,
		       COALESCE(room_host, ''), COALESCE(room_master_port, 0),
		       COALESCE(room_game_port, 0), COALESCE(room_name_port, 0), COALESCE(room, '')
		FROM game_server
		WHERE state = 'free'
		  AND transport = $3
		  AND capacity >= $1
		  AND last_heartbeat > now() - make_interval(secs => $2)
		ORDER BY server_id
		LIMIT 1
		FOR UPDATE SKIP LOCKED`,
		req.PlayerCount, p.timings.HeartbeatTimeout.Seconds(), transportName).
		Scan(&serverID, &picked.transport, &picked.host, &picked.master, &picked.game, &picked.name, &picked.room)
	if errors.Is(err, pgx.ErrNoRows) {
		return Allocation{}, false, ErrNoCapacity
	}
	if err != nil {
		return Allocation{}, false, fmt.Errorf("reserve a free game server for match %q: %w", req.MatchID, err)
	}

	// A proxied match is bound to one proxy of its region (design/39 §3.3).
	var proxy *transport.ProxyRef
	if usesProxy(picked.transport) {
		if proxy, err = p.pickProxy(ctx, tx, req.Region, req.PlayerCount, false); err != nil {
			return Allocation{}, false, err
		}
	}
	proxyID, proxyAddress, proxyPort := proxyColumns(proxy)

	var alloc Allocation
	err = tx.QueryRow(ctx, `
		INSERT INTO allocation (
			allocation_id, server_id, party_id, match_id, player_ids, player_count,
			status, expires_at, leader_id, proxy_id, proxy_address, proxy_port
		)
		VALUES (
			gen_random_uuid(), $2, NULL, $1::text::uuid, NULL, $3, 'reserved',
			now() + make_interval(secs => $4), NULL, $5, $6, $7
		)
		RETURNING allocation_id::text, server_id, status, expires_at`,
		req.MatchID, serverID, int16(req.PlayerCount), p.timings.ReservationTTL.Seconds(), proxyID, proxyAddress, proxyPort).
		Scan(&alloc.AllocationID, &alloc.ServerID, &alloc.Status, &alloc.ExpiresAt)
	if err != nil {
		// Unchanged: ReserveMatch inspects this for the live-match unique violation
		// to tell a lost race from a real database failure.
		return Allocation{}, false, err
	}
	alloc.Transport = picked.transport
	alloc.Endpoint = picked.endpoint()
	alloc.Proxy = proxy

	if _, err := tx.Exec(ctx, `
		UPDATE game_server
		SET state = 'reserved', allocation_id = $1::text::uuid
		WHERE server_id = $2`, alloc.AllocationID, serverID); err != nil {
		return Allocation{}, false, fmt.Errorf("mark game server %q reserved for match %q: %w", serverID, req.MatchID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Allocation{}, false, fmt.Errorf("commit match reservation for %q: %w", req.MatchID, err)
	}
	return alloc, true, nil
}

// liveMatch reads and locks a match's live allocation, if it has one. A match with no
// hold yields pgx.ErrNoRows, which ReserveMatch reads as "reserve a server".
//
// FOR UPDATE OF a keeps the lock set exactly the allocation row, so this statement
// cannot change the lock order the rest of the package depends on. The server row is
// joined unlocked for the same reason liveAllocation joins it: only the allocation is
// being decided here.
func liveMatch(ctx context.Context, tx pgx.Tx, matchID string) (Allocation, *targetRow, int, error) {
	var alloc Allocation
	var onServer targetRow
	var count int
	err := tx.QueryRow(ctx, `
		SELECT a.allocation_id::text, a.server_id, a.status, a.expires_at, a.player_count,
		       g.transport, COALESCE(g.room_host, ''), COALESCE(g.room_master_port, 0),
		       COALESCE(g.room_game_port, 0), COALESCE(g.room_name_port, 0), COALESCE(g.room, ''),
		       COALESCE(a.host_player_id::text, ''),
		       `+boundProxySQL+`
		FROM allocation a
		JOIN game_server g ON g.server_id = a.server_id
		WHERE a.match_id = $1::text::uuid
		  AND a.status IN ('reserved', 'active')
		FOR UPDATE OF a`, matchID).
		Scan(&alloc.AllocationID, &alloc.ServerID, &alloc.Status, &alloc.ExpiresAt, &count,
			&onServer.transport, &onServer.host, &onServer.master, &onServer.game, &onServer.name, &onServer.room,
			&alloc.HostPlayerID,
			&onServer.proxy.id, &onServer.proxy.address, &onServer.proxy.port, &onServer.proxy.region)
	if errors.Is(err, pgx.ErrNoRows) {
		return Allocation{}, nil, 0, err
	}
	if err != nil {
		return Allocation{}, nil, 0, fmt.Errorf("read live allocation for match %q: %w", matchID, err)
	}
	return alloc, &onServer, count, nil
}

// isLiveMatchConflict reports whether err is the unique violation the live-match index
// raises when two requests race to create one match's allocation. The constraint name
// is checked as well as the code, so a future unique index on this table cannot be
// mistaken for this one.
func isLiveMatchConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "allocation_live_match"
}

// MatchTicketTarget returns the live allocation a match holds, the server it is on and the
// proxy it is bound to: what a player's join ticket for that match is signed for
// (03-matchmaker R21: a ticket is minted per request and never stored).
//
// A match allocation records no players, so this does not check who is asking: the
// Matchmaker, which formed the match, is the one that knows its players, and only its key
// reaches the route that calls this. ErrAllocationEnded means the match had an allocation and
// it has ended, so there is nothing left to join; ErrNotFound means the Allocator never held
// one for that match.
func (p *Pool) MatchTicketTarget(ctx context.Context, matchID string) (TicketBinding, error) {
	if err := ValidateMatchID(matchID); err != nil {
		return TicketBinding{}, err
	}

	var b TicketBinding
	err := p.db.QueryRow(ctx, `
		SELECT a.allocation_id::text, a.server_id, COALESCE(a.proxy_id, ''), COALESCE(gp.region, '')
		FROM allocation a LEFT JOIN gameplay_proxy gp ON gp.proxy_id = a.proxy_id
		WHERE a.match_id = $1::text::uuid AND a.status IN ('reserved', 'active')`, matchID).
		Scan(&b.AllocationID, &b.ServerID, &b.ProxyID, &b.ProxyRegion)
	if err == nil {
		return b, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return TicketBinding{}, fmt.Errorf("read the live allocation of match %q: %w", matchID, err)
	}

	var held bool
	if err := p.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM allocation WHERE match_id = $1::text::uuid)`, matchID).Scan(&held); err != nil {
		return TicketBinding{}, fmt.Errorf("read the allocations of match %q: %w", matchID, err)
	}
	if held {
		return TicketBinding{}, ErrAllocationEnded
	}
	return TicketBinding{}, ErrNotFound
}

// MatchAllocation returns the allocation a match holds: its live one while there is one, and
// once none is live the newest it held, with the reason it ended. ErrNotFound means the
// Allocator never held one for that match.
//
// It is what the Matchmaker's repair asks instead of assuming (03-matchmaker §7.4, R20): a
// formation that crashed after reserving finds out here whether its reservation landed, and a
// match whose end callback it never saw finds out whether its server is still up. Live comes
// first rather than newest, because a match can hold a released reservation and a later live
// one, and the live one is the server the match is on.
func (p *Pool) MatchAllocation(ctx context.Context, matchID string) (AllocationInfo, error) {
	if err := ValidateMatchID(matchID); err != nil {
		return AllocationInfo{}, err
	}

	var info AllocationInfo
	err := p.db.QueryRow(ctx, `
		SELECT allocation_id::text, party_id::text, match_id::text, server_id, status, end_reason,
		       player_ids::text[], player_count, leader_id::text, host_player_id::text, created_at, expires_at, ended_at
		FROM allocation
		WHERE match_id = $1::text::uuid
		ORDER BY status IN ('reserved', 'active') DESC, created_at DESC, allocation_id DESC
		LIMIT 1`, matchID).
		Scan(&info.AllocationID, &info.PartyID, &info.MatchID, &info.ServerID, &info.Status,
			&info.EndReason, &info.PlayerIDs, &info.PlayerCount, &info.LeaderID, &info.HostPlayerID,
			&info.CreatedAt, &info.ExpiresAt, &info.EndedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return AllocationInfo{}, ErrNotFound
	}
	if err != nil {
		return AllocationInfo{}, fmt.Errorf("get the allocation of match %q: %w", matchID, err)
	}
	return info, nil
}

// Release ends a reservation early and returns its server to the pool.
//
// It is what a caller does when the match cannot start after all: the hold exists only
// until the players connect, and waiting out the TTL would keep a server out of the pool
// for a whole reservation lifetime for nothing. Releasing an allocation that has already
// ended is a no-op success rather than an error, because a retried DELETE after a lost
// response must not look like a failure; an id that names no allocation is ErrNotFound.
//
// The server is freed only while it still points at this allocation, so a server that
// re-registered and took a different hold is not freed by a stale release.
func (p *Pool) Release(ctx context.Context, allocationID string) error {
	if err := ValidateAllocationID(allocationID); err != nil {
		return err
	}

	tx, err := p.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin release transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Which server holds it, read unlocked. The lock order in this package is
	// game_server then allocation (Heartbeat, Ended, ExpireReservations), so the server
	// is locked before the allocation row is.
	var serverID string
	err = tx.QueryRow(ctx, `
		SELECT server_id FROM allocation WHERE allocation_id = $1::text::uuid`, allocationID).Scan(&serverID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("read allocation %q for release: %w", allocationID, err)
	}

	var locked string
	err = tx.QueryRow(ctx, `
		SELECT server_id FROM game_server WHERE server_id = $1 FOR UPDATE`, serverID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		// The allocation's foreign key makes this unreachable; treat it as a plain
		// not-found rather than a 500 if the row is ever removed out of band.
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock game server %q for release: %w", serverID, err)
	}

	var status string
	var hasParty bool
	err = tx.QueryRow(ctx, `
		SELECT status, party_id IS NOT NULL
		FROM allocation
		WHERE allocation_id = $1::text::uuid
		FOR UPDATE`, allocationID).Scan(&status, &hasParty)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock allocation %q for release: %w", allocationID, err)
	}

	if status != "reserved" && status != "active" {
		// Already spent. Commit nothing and report success: the caller's intent — the
		// server is not held for this match any more — already holds.
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit no-op release for %q: %w", allocationID, err)
		}
		return nil
	}

	// A party allocation still owes Session a callback; a match allocation does not. Every
	// other end of a match allocation goes to the Matchmaker through the outbox, but a
	// release is the Matchmaker handing the server back itself, so there is nobody to tell.
	if _, err := tx.Exec(ctx, `
		UPDATE allocation
		SET status = 'ended',
		    end_reason = 'released',
		    ended_at = now(),
		    callback_pending = $2
		WHERE allocation_id = $1::text::uuid
		  AND status IN ('reserved', 'active')`, allocationID, hasParty); err != nil {
		return fmt.Errorf("release allocation %q: %w", allocationID, err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE game_server
		SET state = 'free', allocation_id = NULL, players_connected = 0
		WHERE server_id = $1
		  AND allocation_id = $2::text::uuid`, serverID, allocationID); err != nil {
		return fmt.Errorf("free game server %q after release: %w", serverID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit release for %q: %w", allocationID, err)
	}
	return nil
}
