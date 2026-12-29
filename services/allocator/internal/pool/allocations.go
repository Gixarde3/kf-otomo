// The allocation half of the registry: reserving a server for a party, reading an
// allocation back, and deciding whether a player may be handed a fresh ticket to it.
//
// Every clock read stays in Postgres. A reservation's expires_at is now() + TTL and a
// server is eligible only while last_heartbeat > now() - timeout, so two Allocator
// instances with skewed clocks still agree on which holds are live and which servers
// are usable. The concurrency guarantee is a pair of database primitives: the free
// server is chosen with FOR UPDATE SKIP LOCKED so no two requests can take the same
// one, and the unique index on live parties rejects a second hold for a party that
// won a race, which Allocate turns into the idempotent path.
package pool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// The api layer maps these to status codes with errors.Is, so they are plain sentinel
// values rather than types carrying detail the client must not see.
var (
	// ErrNoCapacity means no free server had enough room for the party and a fresh
	// enough heartbeat. It is distinct from a database error so Session can tell
	// "the pool is full, retry later" from "something is broken".
	ErrNoCapacity = errors.New("no free game server with enough capacity")

	// ErrAllocationConflict means the party already holds a live allocation for a
	// different set of players. Reusing a party id with a different roster is a
	// client bug and must not overwrite the hold the original players are using.
	ErrAllocationConflict = errors.New("party has a live allocation with a different player set")

	// ErrNotFound means no allocation matched the id or party asked about. It covers
	// both "no such id" and "that player was never in this allocation", because the
	// caller cannot act differently on the two.
	ErrNotFound = errors.New("allocation not found")

	// ErrAllocationEnded means the allocation is real but no longer live. It is a
	// conflict rather than a not-found because the caller's reference is valid, just
	// spent.
	ErrAllocationEnded = errors.New("allocation is not live")
)

// maxPartySize is the largest party the schema and the wire contract allow. It is a
// constant rather than a configuration value because the allocation table's CHECK and
// ValidateAllocationRequest must never disagree.
const maxPartySize = 8

// Timings are the durations the allocation path compares against the database clock.
// They are injected rather than read from config inside this package, so the registry
// stays independent of how the service is configured and the tests can pin them.
type Timings struct {
	// HeartbeatTimeout is how stale a server's last heartbeat may be before it is no
	// longer eligible for a new reservation.
	HeartbeatTimeout time.Duration

	// ReservationTTL is how long a fresh reservation is held before it expires.
	ReservationTTL time.Duration
}

// Allocation is a party's hold on a server as the create response reports it. It
// carries only what the registry owns; the per-player tickets are added by the api layer,
// which is where the issuer lives, and the descriptor is what the transport module makes
// of Transport and Endpoint.
//
// Transport and Endpoint are the server's, read in the same locked statement that picks
// it: a placement's descriptor must describe the record that was actually reserved, not
// one that is re-read after the transaction and may have re-registered since. Endpoint is
// nil for a transport that names no target, which is how otomo-udp is described.
type Allocation struct {
	AllocationID string            `json:"allocation_id"`
	ServerID     string            `json:"server_id"`
	Status       string            `json:"status"`
	ExpiresAt    time.Time         `json:"expires_at"`
	Transport    string            `json:"transport"`
	Endpoint     *transport.Target `json:"endpoint,omitempty"`
	// HostPlayerID is the chosen host when the placement is a p2p_host room.
	HostPlayerID string `json:"host_player_id,omitempty"`
	// Proxy is the registered Gameplay Proxy the allocation is bound to (design/39 §3), or
	// nil when it was made without the proxy registry. Its id goes into every ticket.
	Proxy *transport.ProxyRef `json:"-"`
}

// TicketBinding is what a ticket for a live allocation is signed for: the allocation, the
// server its srv claim names and the proxy its prx claim names (empty when unbound).
type TicketBinding struct {
	AllocationID string
	ServerID     string
	ProxyID      string
	// ProxyRegion is the bound proxy's registered region, which the ticket's region claim
	// names (design/43 §4); empty for an unbound placement or a proxy row that is gone,
	// and the issuer then stamps its own.
	ProxyRegion string
}

// targetRow is the transport half of the game_server row a placement landed on: which
// transport serves it, and the columns that transport's target is made of.
type targetRow struct {
	transport string
	host      string
	master    int32
	game      int32
	name      int32
	room      string
	// proxy is the allocation's bound proxy, read with a live allocation.
	proxy boundProxy
}

// endpoint returns the record's target, or nil when the transport names none.
//
// It keys on the transport name rather than on whether the columns happen to be set, so a
// stray value can never turn an otomo-udp placement into one that publishes an address
// nobody configured.
func (r targetRow) endpoint() *transport.Target {
	if r.transport != transport.Photon {
		return nil
	}
	return &transport.Target{
		Host:  r.host,
		Ports: transport.Ports{Master: int(r.master), Game: int(r.game), Name: int(r.name)},
		Room:  r.room,
	}
}

// AllocationInfo is the full row the GET routes return. EndReason and EndedAt are
// pointers so a live allocation renders an explicit JSON null rather than a zero value
// that reads like a real end reason or timestamp.
type AllocationInfo struct {
	AllocationID string `json:"allocation_id"`
	// PartyID and MatchID say which kind of hold this is: exactly one of them is set
	// (the allocation_origin_check constraint). A party allocation has players; a
	// match allocation has the size it reserved and no player ids, because Session
	// owns membership and the Matchmaker names it only when it has a roster.
	PartyID     *string  `json:"party_id"`
	MatchID     *string  `json:"match_id,omitempty"`
	ServerID    string   `json:"server_id"`
	Status      string   `json:"status"`
	EndReason   *string  `json:"end_reason"`
	PlayerIDs   []string `json:"player_ids"`
	PlayerCount *int     `json:"player_count,omitempty"`
	LeaderID    *string  `json:"leader_id"`
	// HostPlayerID is the chosen host of a p2p_host room, omitted for every other placement.
	HostPlayerID *string    `json:"host_player_id,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	ExpiresAt    time.Time  `json:"expires_at"`
	EndedAt      *time.Time `json:"ended_at"`
}

// ValidateLeader checks the optional party leader of an allocation request and returns it
// lowercase, like the player ids. An empty leader means "not given" and is allowed; a
// given one must be a UUID and one of the (already normalised) players.
func ValidateLeader(leaderID string, players []string) (string, error) {
	if leaderID == "" {
		return "", nil
	}
	if !uuidPattern.MatchString(leaderID) {
		return "", fmt.Errorf("leader_id %q is not a UUID", leaderID)
	}
	leaderID = strings.ToLower(leaderID)
	if !slices.Contains(players, leaderID) {
		return "", fmt.Errorf("leader_id %q is not one of player_ids", leaderID)
	}
	return leaderID, nil
}

// ValidatePartyID checks that a party id is a UUID. It is exported so the api layer can
// answer 400 naming party_id before the store sees it; Postgres would otherwise report
// the bad cast as an internal error.
func ValidatePartyID(partyID string) error {
	if !uuidPattern.MatchString(partyID) {
		return fmt.Errorf("party_id %q is not a UUID", partyID)
	}
	return nil
}

// ValidatePlayerID checks that a single player id is a UUID, for the ticket route's
// body. The store compares player_ids as a uuid[], so a non-UUID has to be rejected in
// Go rather than discovered by the cast.
func ValidatePlayerID(playerID string) error {
	if !uuidPattern.MatchString(playerID) {
		return fmt.Errorf("player_id %q is not a UUID", playerID)
	}
	return nil
}

// ValidateAllocationRequest checks a create-allocation request against the wire
// contract and returns the player ids normalised to lowercase and sorted.
//
// Returning a sorted slice is what lets Allocate compare the request against a stored
// allocation with slices.Equal: the contract cares about the set of players, not their
// order, and Postgres stores uuids in their canonical lowercase spelling, so lowering
// the request is enough to make the two representations comparable.
func ValidateAllocationRequest(partyID string, playerIDs []string) ([]string, error) {
	if err := ValidatePartyID(partyID); err != nil {
		return nil, err
	}
	if len(playerIDs) < 1 || len(playerIDs) > maxPartySize {
		return nil, fmt.Errorf("player_ids must have between 1 and %d players", maxPartySize)
	}

	normalised := make([]string, 0, len(playerIDs))
	seen := make(map[string]struct{}, len(playerIDs))
	for _, id := range playerIDs {
		if !uuidPattern.MatchString(id) {
			return nil, fmt.Errorf("player_ids contains %q, which is not a UUID", id)
		}
		id = strings.ToLower(id)
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("player_ids contains %q more than once", id)
		}
		seen[id] = struct{}{}
		normalised = append(normalised, id)
	}
	slices.Sort(normalised)
	return normalised, nil
}

// Allocate reserves a server for a party, or returns the party's existing live
// allocation when the request is an idempotent retry.
//
// created reports which happened, so the api layer can answer 201 or 200. The
// reservation is one transaction: the free-server pick is FOR UPDATE SKIP LOCKED, so
// concurrent requests never choose the same server, and the unique index on live
// parties is the other half of the guarantee, rejecting a second hold for one party.
//
// Requests for the same party are serialised by an advisory lock (see allocate). If
// one still slips between the "no live allocation" check and the insert, the loser's
// insert fails with 23505 on allocation_live_party. That is not an error:
// the whole operation is redone once, at which point the winner's committed row is
// visible and takes the idempotent path. A second loss means the winner ended its
// allocation in between and the retry genuinely lost capacity again, which is
// reported rather than retried forever.
func (p *Pool) Allocate(ctx context.Context, partyID, leaderID string, playerIDs []string) (Allocation, bool, error) {
	return p.AllocateParty(ctx, PartyRequest{PartyID: partyID, LeaderID: leaderID, PlayerIDs: playerIDs})
}

// PartyRequest is a party allocation with the optional transport fields of design 31 §2.
//
// Transport is new on the party route: empty keeps the old behaviour (any free server,
// whatever its transport; never a room, because a room row is never free), a name restricts
// the pick to that transport, and p2p_host creates a room with Host's candidates.
type PartyRequest struct {
	PartyID   string
	LeaderID  string
	PlayerIDs []string
	Transport string
	Host      HostRequest
}

// accepts reports whether a live allocation on a server of transport t satisfies the request.
func (r PartyRequest) accepts(t string) bool {
	if r.Transport == "" {
		return true
	}
	return t == r.Transport || (r.Host.Fallback != "" && t == r.Host.Fallback)
}

// AllocateParty is Allocate with a transport and, for p2p_host, a host request.
func (p *Pool) AllocateParty(ctx context.Context, req PartyRequest) (Allocation, bool, error) {
	players, err := ValidateAllocationRequest(req.PartyID, req.PlayerIDs)
	if err != nil {
		return Allocation{}, false, err
	}
	leader, err := ValidateLeader(req.LeaderID, players)
	if err != nil {
		return Allocation{}, false, err
	}
	if req.Transport == transport.P2PHost {
		if err := ValidateHostRequest(req.Host, players, len(players)); err != nil {
			return Allocation{}, false, err
		}
		if req.Host.LeaderID == "" {
			req.Host.LeaderID = leader
		}
	}
	req.PlayerIDs, req.LeaderID = players, leader

	for attempt := 0; attempt < 2; attempt++ {
		alloc, created, err := p.allocate(ctx, req)
		if err == nil {
			return alloc, created, nil
		}
		if !isLivePartyConflict(err) {
			return Allocation{}, false, err
		}
	}
	return Allocation{}, false, fmt.Errorf("allocate for party %q: lost the live-allocation race twice", req.PartyID)
}

// allocate runs one reservation attempt in its own transaction. A 23505 on the live
// party index is returned unchanged so Allocate can recognise it and retry; every
// other error is wrapped with the context needed to debug it.
func (p *Pool) allocate(ctx context.Context, req PartyRequest) (Allocation, bool, error) {
	partyID, leader, players := req.PartyID, req.LeaderID, req.PlayerIDs
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return Allocation{}, false, fmt.Errorf("begin allocate transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialise requests for the same party before looking at anything. Without this,
	// concurrent retries for one party all see "no live allocation"; the first locks
	// the only free server and the rest skip it (SKIP LOCKED) and report no_capacity
	// instead of waiting to find the first one's allocation. A transaction-scoped
	// advisory lock keyed on the party makes a duplicate wait for the first to commit
	// and then take the idempotent path, while different parties still reserve in
	// parallel. The 23505 retry in Allocate stays as the backstop.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, partyID); err != nil {
		return Allocation{}, false, fmt.Errorf("lock party %q: %w", partyID, err)
	}

	existing, onServer, existingPlayers, err := liveAllocation(ctx, tx, partyID)
	switch {
	case err == nil:
		if !samePlayerSet(existingPlayers, players) || !req.accepts(onServer.transport) {
			return Allocation{}, false, ErrAllocationConflict
		}
		// The committed allocation already satisfies the request. Tickets are
		// stateless and cheap, so the api layer mints fresh ones from this result;
		// there is nothing to write, and the deferred rollback is the cleanest exit.
		existing.Transport = onServer.transport
		existing.Endpoint = onServer.endpoint()
		existing.Proxy = onServer.proxy.ref()
		return existing, false, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return Allocation{}, false, err
	}

	// A peer-hosted launch creates a room; a refusal falls back when the request names a
	// fallback, exactly as the match path does.
	wanted := req.Transport
	if wanted == transport.P2PHost {
		alloc, err := p.reserveRoom(ctx, tx, roomRequest{
			partyID: partyID, players: players, playerCount: len(players), host: req.Host,
		})
		switch {
		case err == nil:
			if err := tx.Commit(ctx); err != nil {
				return Allocation{}, false, fmt.Errorf("commit room for party %q: %w", partyID, err)
			}
			return alloc, true, nil
		case req.Host.Fallback != "" && (errors.Is(err, ErrNoHost) || errors.Is(err, ErrNoCapacity)):
			wanted = req.Host.Fallback
		default:
			return Allocation{}, false, err
		}
	}

	// SKIP LOCKED is the reservation guarantee: a server another transaction is
	// holding is skipped rather than waited for, so two requests cannot both take
	// the same free server, and a request that finds nothing is free to answer
	// no_capacity immediately.
	//
	// The transport columns come back with the row because the descriptor a client
	// receives has to describe the record this transaction reserved. They take no part
	// in eligibility: a room server is allocated exactly like a proxied one.
	var serverID string
	var picked targetRow
	err = tx.QueryRow(ctx, `
		SELECT server_id, transport,
		       COALESCE(room_host, ''), COALESCE(room_master_port, 0),
		       COALESCE(room_game_port, 0), COALESCE(room_name_port, 0), COALESCE(room, '')
		FROM game_server
		WHERE state = 'free'
		  AND capacity >= $1
		  AND last_heartbeat > now() - make_interval(secs => $2)
		  AND ($3 = '' OR transport = $3)
		ORDER BY server_id
		LIMIT 1
		FOR UPDATE SKIP LOCKED`,
		int16(len(players)), p.timings.HeartbeatTimeout.Seconds(), wanted).
		Scan(&serverID, &picked.transport, &picked.host, &picked.master, &picked.game, &picked.name, &picked.room)
	if errors.Is(err, pgx.ErrNoRows) {
		return Allocation{}, false, ErrNoCapacity
	}
	if err != nil {
		return Allocation{}, false, fmt.Errorf("reserve a free game server for party %q: %w", partyID, err)
	}

	// A proxied server is reached through one proxy of the region, which the descriptor
	// and every ticket name (design/39 §3.3).
	var proxy *transport.ProxyRef
	if usesProxy(picked.transport) {
		if proxy, err = p.pickProxy(ctx, tx, "", len(players), false); err != nil {
			return Allocation{}, false, err
		}
	}
	proxyID, proxyAddress, proxyPort := proxyColumns(proxy)

	var alloc Allocation
	err = tx.QueryRow(ctx, `
		INSERT INTO allocation (
			allocation_id, party_id, server_id, player_ids, status, expires_at, leader_id,
			proxy_id, proxy_address, proxy_port
		)
		VALUES (
			gen_random_uuid(), $1::text::uuid, $2, $3::text[]::uuid[], 'reserved',
			now() + make_interval(secs => $4), NULLIF($5, '')::uuid, $6, $7, $8
		)
		RETURNING allocation_id::text, server_id, status, expires_at`,
		partyID, serverID, players, p.timings.ReservationTTL.Seconds(), leader, proxyID, proxyAddress, proxyPort).
		Scan(&alloc.AllocationID, &alloc.ServerID, &alloc.Status, &alloc.ExpiresAt)
	if err != nil {
		// Unchanged: Allocate inspects this for the live-party unique violation to
		// tell a lost race from a real database failure.
		return Allocation{}, false, err
	}
	alloc.Transport = picked.transport
	alloc.Endpoint = picked.endpoint()
	alloc.Proxy = proxy

	if _, err := tx.Exec(ctx, `
		UPDATE game_server
		SET state = 'reserved', allocation_id = $1::text::uuid
		WHERE server_id = $2`, alloc.AllocationID, serverID); err != nil {
		return Allocation{}, false, fmt.Errorf("mark game server %q reserved: %w", serverID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Allocation{}, false, fmt.Errorf("commit allocation for party %q: %w", partyID, err)
	}
	return alloc, true, nil
}

// liveAllocation reads and locks a party's live allocation, if it has one. A party
// with no hold yields pgx.ErrNoRows, which Allocate reads as "reserve a server".
//
// The join brings back the transport of the server the allocation holds, because the
// idempotent path answers with a descriptor too: a retry must be told where to go, and
// re-reading the server row afterwards would describe a record that may have
// re-registered in between. FOR UPDATE OF a keeps the lock set exactly what it was — the
// allocation row — so this statement cannot change the lock order the rest of the package
// depends on.
func liveAllocation(ctx context.Context, tx pgx.Tx, partyID string) (Allocation, *targetRow, []string, error) {
	var alloc Allocation
	var onServer targetRow
	var players []string
	err := tx.QueryRow(ctx, `
		SELECT a.allocation_id::text, a.server_id, a.status, a.expires_at, a.player_ids::text[],
		       g.transport, COALESCE(g.room_host, ''), COALESCE(g.room_master_port, 0),
		       COALESCE(g.room_game_port, 0), COALESCE(g.room_name_port, 0), COALESCE(g.room, ''),
		       COALESCE(a.host_player_id::text, ''),
		       `+boundProxySQL+`
		FROM allocation a
		JOIN game_server g ON g.server_id = a.server_id
		WHERE a.party_id = $1::text::uuid
		  AND a.status IN ('reserved', 'active')
		FOR UPDATE OF a`, partyID).
		Scan(&alloc.AllocationID, &alloc.ServerID, &alloc.Status, &alloc.ExpiresAt, &players,
			&onServer.transport, &onServer.host, &onServer.master, &onServer.game, &onServer.name, &onServer.room,
			&alloc.HostPlayerID,
			&onServer.proxy.id, &onServer.proxy.address, &onServer.proxy.port, &onServer.proxy.region)
	if errors.Is(err, pgx.ErrNoRows) {
		return Allocation{}, nil, nil, err
	}
	if err != nil {
		return Allocation{}, nil, nil, fmt.Errorf("read live allocation for party %q: %w", partyID, err)
	}
	return alloc, &onServer, players, nil
}

// samePlayerSet compares a stored player list with the request's normalised one. Both
// sides are lowercase; the stored slice is not guaranteed sorted, so it is copied
// before sorting rather than reordered in place.
func samePlayerSet(stored, requested []string) bool {
	if len(stored) != len(requested) {
		return false
	}
	sorted := slices.Clone(stored)
	slices.Sort(sorted)
	return slices.Equal(sorted, requested)
}

// isLivePartyConflict reports whether err is the unique violation the live-party index
// raises when two requests race to create the same party's allocation. The constraint
// name is checked as well as the code, so a future unique index on this table cannot be
// mistaken for this one.
func isLivePartyConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "allocation_live_party"
}

// Get returns one allocation by id, live or ended. The api layer validates the id
// before calling so a malformed one is a 400; the store re-checks so a direct caller
// cannot hand Postgres a bad uuid.
func (p *Pool) Get(ctx context.Context, id string) (AllocationInfo, error) {
	if err := ValidateAllocationID(id); err != nil {
		return AllocationInfo{}, err
	}

	var info AllocationInfo
	err := p.db.QueryRow(ctx, `
		SELECT allocation_id::text, party_id::text, match_id::text, server_id, status, end_reason,
		       player_ids::text[], player_count, leader_id::text, host_player_id::text, created_at, expires_at, ended_at
		FROM allocation
		WHERE allocation_id = $1::text::uuid`, id).
		Scan(&info.AllocationID, &info.PartyID, &info.MatchID, &info.ServerID, &info.Status,
			&info.EndReason, &info.PlayerIDs, &info.PlayerCount, &info.LeaderID, &info.HostPlayerID,
			&info.CreatedAt, &info.ExpiresAt, &info.EndedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return AllocationInfo{}, ErrNotFound
	}
	if err != nil {
		return AllocationInfo{}, fmt.Errorf("get allocation %q: %w", id, err)
	}
	return info, nil
}

// Latest returns a party's most recently created allocation, live or ended. It backs
// Session's repair poll for a callback it missed: the latest row is the one whose end
// it was never told about. allocation_id breaks a created_at tie so the answer is
// deterministic even when two rows share the database's transaction timestamp.
func (p *Pool) Latest(ctx context.Context, partyID string) (AllocationInfo, error) {
	if err := ValidatePartyID(partyID); err != nil {
		return AllocationInfo{}, err
	}

	var info AllocationInfo
	err := p.db.QueryRow(ctx, `
		SELECT allocation_id::text, party_id::text, match_id::text, server_id, status, end_reason,
		       player_ids::text[], player_count, leader_id::text, host_player_id::text, created_at, expires_at, ended_at
		FROM allocation
		WHERE party_id = $1::text::uuid
		ORDER BY created_at DESC, allocation_id DESC
		LIMIT 1`, partyID).
		Scan(&info.AllocationID, &info.PartyID, &info.MatchID, &info.ServerID, &info.Status,
			&info.EndReason, &info.PlayerIDs, &info.PlayerCount, &info.LeaderID, &info.HostPlayerID,
			&info.CreatedAt, &info.ExpiresAt, &info.EndedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return AllocationInfo{}, ErrNotFound
	}
	if err != nil {
		return AllocationInfo{}, fmt.Errorf("get latest allocation for party %q: %w", partyID, err)
	}
	return info, nil
}

// TicketTarget validates that playerID belongs to a live allocation and returns what a
// ticket for it is signed for: the server it is on and the proxy it is bound to.
//
// Membership is checked before liveness, so a player who was never in the allocation
// gets not_found rather than allocation_ended; only a real member of a spent
// allocation is told the allocation ended.
func (p *Pool) TicketTarget(ctx context.Context, allocationID, playerID string) (TicketBinding, error) {
	if err := ValidateAllocationID(allocationID); err != nil {
		return TicketBinding{}, err
	}
	if err := ValidatePlayerID(playerID); err != nil {
		return TicketBinding{}, err
	}

	b := TicketBinding{AllocationID: allocationID}
	var status string
	var players []string
	err := p.db.QueryRow(ctx, `
		SELECT a.server_id, COALESCE(a.proxy_id, ''), COALESCE(gp.region, ''), a.status, a.player_ids::text[]
		FROM allocation a LEFT JOIN gameplay_proxy gp ON gp.proxy_id = a.proxy_id
		WHERE a.allocation_id = $1::text::uuid`, allocationID).
		Scan(&b.ServerID, &b.ProxyID, &b.ProxyRegion, &status, &players)
	if errors.Is(err, pgx.ErrNoRows) {
		return TicketBinding{}, ErrNotFound
	}
	if err != nil {
		return TicketBinding{}, fmt.Errorf("read allocation %q for a ticket: %w", allocationID, err)
	}

	// Stored player_ids are a uuid[], so they come back in Postgres's canonical
	// lowercase; normalising the request is enough to compare them as text.
	if !slices.Contains(players, strings.ToLower(playerID)) {
		return TicketBinding{}, ErrNotFound
	}
	if status != "reserved" && status != "active" {
		return TicketBinding{}, ErrAllocationEnded
	}
	return b, nil
}
