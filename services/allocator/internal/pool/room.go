// Peer-hosted rooms (design 31; docs/p2p-wire-contract.md §7).
//
// A room is an allocation on a game_server row whose transport is p2p_host. The row is
// inserted 'reserved' in the reservation transaction and can never become 'free' (migration
// 00007's trigger turns every "SET state = 'free'" on it into 'dead'), so the free-server
// picks of the party and dedicated paths cannot reach it without being edited. Everything
// after the reservation — the outbox, the repair reads, reservation expiry, the reaper — is
// the code dedicated servers already run: a room is reaped when its relay stops reporting it,
// exactly as a server is when it stops heartbeating.
package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/allocator/internal/hostselect"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

var (
	// ErrNoHost means no candidate may host and the request named no fallback. It is a
	// 409, not a 503: a retry with the same members cannot succeed.
	ErrNoHost = errors.New("no eligible host among the candidates")

	// ErrNotRoom means a room route named a server that is not a peer-hosted room.
	ErrNotRoom = errors.New("server is not a p2p_host room")

	// ErrNotHost means a host claim was asked for a player who is not the room's host.
	ErrNotHost = errors.New("player is not the room's host")

	// ErrHostKeyRequired means the room's host asked for a claim without a host key: the
	// host never gets a client claim to its own room.
	ErrHostKeyRequired = errors.New("the room's host must present a host key")

	// ErrNotP2P means a host key was sent for an allocation that is not a room.
	ErrNotP2P = errors.New("allocation is not a p2p_host room")
)

// NoHostError carries why each candidate was refused, for a log line. It matches ErrNoHost.
type NoHostError struct {
	Refused map[string]string
}

func (e *NoHostError) Error() string { return ErrNoHost.Error() }

// Is makes errors.Is(err, ErrNoHost) true.
func (e *NoHostError) Is(target error) bool { return target == ErrNoHost }

// P2PConfig is the registry's peer-hosted configuration. Selector picks the host; Policy is
// the default policy a request's own host_policy overrides field by field; StatsWindow is
// how far back a candidate's record reaches (design 31 §2: 30 days).
type P2PConfig struct {
	Selector    hostselect.Selector
	Policy      hostselect.Policy
	StatsWindow time.Duration
}

// WithP2P enables room reservations. It returns p so main can chain it after New.
func (p *Pool) WithP2P(cfg P2PConfig) *Pool {
	if cfg.StatsWindow <= 0 {
		cfg.StatsWindow = 30 * 24 * time.Hour
	}
	p.p2p = cfg
	return p
}

// HostRequest is the peer-hosted half of a reservation: who may host, how strictly, and
// what to fall back to when nobody may. It is empty for every other transport.
type HostRequest struct {
	Candidates []hostselect.Candidate
	// Policy overrides fields of the registry's default policy; nil keeps it whole.
	Policy *hostselect.Override
	// LeaderID wins a tie; empty when there is no leader.
	LeaderID string
	// Fallback is the transport to reserve on when no host is eligible or the relay is
	// full; empty means refuse.
	Fallback string
}

// ValidateHostRequest checks a room request's candidates and fallback. players, when
// non-nil, is the party's roster and every candidate must be in it. A solo match is valid:
// the one player hosts a room nobody else joins (a pool that admits solo parties would
// otherwise form matches the allocator refuses forever).
func ValidateHostRequest(h HostRequest, players []string, playerCount int) error {
	if playerCount < 1 || playerCount > transport.MaxRoomPlayers {
		return fmt.Errorf("a p2p_host match has between 1 and %d players, not %d", transport.MaxRoomPlayers, playerCount)
	}
	ids, err := hostselect.Validate(h.Candidates, uuidPattern.MatchString)
	if err != nil {
		return err
	}
	if err := hostselect.ValidateOverride(h.Policy); err != nil {
		return err
	}
	if players != nil {
		for _, id := range ids {
			if !slices.Contains(players, id) {
				return fmt.Errorf("host candidate %q is not one of player_ids", id)
			}
		}
	}
	if h.LeaderID != "" && !uuidPattern.MatchString(h.LeaderID) {
		return fmt.Errorf("leader_id %q is not a UUID", h.LeaderID)
	}
	if h.Fallback == transport.P2PHost {
		return errors.New("fallback_transport must not be p2p_host")
	}
	return nil
}

// roomRequest is what reserveRoom needs, whichever route asked.
type roomRequest struct {
	matchID     string // exactly one of matchID and partyID
	partyID     string
	players     []string // party only
	playerCount int
	host        HostRequest
	region      string // empty: the pool's own
}

// newRoomID returns "room-" and 32 random lowercase hex digits.
func newRoomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate a room id: %w", err)
	}
	return "room-" + hex.EncodeToString(b[:]), nil
}

// reserveRoom picks a host and creates the room row and its allocation inside tx. It
// answers ErrNoCapacity when the relay cannot take another room and a *NoHostError when no
// candidate may host; the caller decides whether a fallback applies.
func (p *Pool) reserveRoom(ctx context.Context, tx pgx.Tx, req roomRequest) (Allocation, error) {
	if p.p2p.Selector == nil {
		return Allocation{}, &NoHostError{Refused: map[string]string{}}
	}

	// Rooms are counted against the relays' reported capacity under one lock, so two
	// reservations cannot both take the last room.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('p2p_host_capacity', 0))`); err != nil {
		return Allocation{}, fmt.Errorf("lock relay capacity: %w", err)
	}
	var maxRooms, live int
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(max_rooms), 0)::int
		FROM relay_status
		WHERE reported_at > now() - make_interval(secs => $1)`,
		p.timings.HeartbeatTimeout.Seconds()).Scan(&maxRooms); err != nil {
		return Allocation{}, fmt.Errorf("read relay capacity: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT count(*)::int
		FROM allocation a
		JOIN game_server g ON g.server_id = a.server_id
		WHERE g.transport = 'p2p_host' AND a.status IN ('reserved', 'active')`).Scan(&live); err != nil {
		return Allocation{}, fmt.Errorf("count live rooms: %w", err)
	}
	if live >= maxRooms {
		return Allocation{}, ErrNoCapacity
	}
	// With a registered fleet the room lives on one relaying proxy of the region that
	// still has room, and every claim for it names that proxy (design/39 §3.5).
	proxy, err := p.pickProxy(ctx, tx, req.region, req.playerCount, true)
	if err != nil {
		return Allocation{}, err
	}
	proxyID, proxyAddress, proxyPort := proxyColumns(proxy)

	ids := make([]string, 0, len(req.host.Candidates))
	for _, c := range req.host.Candidates {
		ids = append(ids, strings.ToLower(c.PlayerID))
	}
	stats, err := hostStats(ctx, tx, ids, p.p2p.StatsWindow)
	if err != nil {
		return Allocation{}, err
	}
	policy := req.host.Policy.Apply(p.p2p.Policy)
	decision := p.p2p.Selector.Select(hostselect.Request{
		Now:        time.Now(),
		Candidates: req.host.Candidates,
		Stats:      stats,
		LeaderID:   req.host.LeaderID,
		Policy:     policy,
	})
	if decision.HostPlayerID == "" {
		return Allocation{}, &NoHostError{Refused: decision.Refused}
	}

	roomID, err := newRoomID()
	if err != nil {
		return Allocation{}, err
	}
	// internal_addr means nothing for a room (the relay sends from its public socket); it
	// is NOT NULL, so it says what the row is. capacity is the room's size.
	if _, err := tx.Exec(ctx, `
		INSERT INTO game_server (server_id, internal_addr, capacity, state, transport, last_heartbeat)
		VALUES ($1, 'relay', $2, 'reserved', 'p2p_host', now())`, roomID, int16(req.playerCount)); err != nil {
		return Allocation{}, fmt.Errorf("create room %q: %w", roomID, err)
	}

	var alloc Allocation
	var players any
	if req.players != nil {
		players = req.players
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO allocation (
			allocation_id, server_id, party_id, match_id, player_ids, player_count,
			status, expires_at, leader_id, host_player_id, proxy_id, proxy_address, proxy_port
		)
		VALUES (
			gen_random_uuid(), $1, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, $4::text[]::uuid[],
			CASE WHEN $3 = '' THEN NULL ELSE $5::smallint END, 'reserved',
			now() + make_interval(secs => $6), NULLIF($7, '')::uuid, $8::text::uuid, $9, $10, $11
		)
		RETURNING allocation_id::text, server_id, status, expires_at`,
		roomID, req.partyID, req.matchID, players, int16(req.playerCount),
		p.timings.ReservationTTL.Seconds(), strings.ToLower(req.host.LeaderID), decision.HostPlayerID,
		proxyID, proxyAddress, proxyPort).
		Scan(&alloc.AllocationID, &alloc.ServerID, &alloc.Status, &alloc.ExpiresAt)
	if err != nil {
		// Returned unwrapped so the caller still recognises a live-match or live-party race.
		return Allocation{}, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE game_server SET allocation_id = $1::text::uuid WHERE server_id = $2`, alloc.AllocationID, roomID); err != nil {
		return Allocation{}, fmt.Errorf("point room %q at its allocation: %w", roomID, err)
	}
	alloc.Transport = transport.P2PHost
	alloc.HostPlayerID = decision.HostPlayerID
	alloc.Proxy = proxy
	return alloc, nil
}

// hostStats reads each candidate's record over window: rooms that ended for a reason the
// host could cause (ended, host_lost, expired) and how many ended cleanly. A release is the
// matchmaker's decision and server_dead/server_restarted the relay's, so neither counts.
func hostStats(ctx context.Context, tx pgx.Tx, ids []string, window time.Duration) (map[string]hostselect.Stats, error) {
	rows, err := tx.Query(ctx, `
		SELECT host_player_id::text,
		       count(*)::int,
		       count(*) FILTER (WHERE end_reason = 'ended')::int
		FROM allocation
		WHERE host_player_id = ANY($1::text[]::uuid[])
		  AND created_at > now() - make_interval(secs => $2)
		  AND end_reason IN ('ended', 'host_lost', 'expired')
		GROUP BY host_player_id`, ids, window.Seconds())
	if err != nil {
		return nil, fmt.Errorf("read host stats: %w", err)
	}
	defer rows.Close()
	out := make(map[string]hostselect.Stats, len(ids))
	for rows.Next() {
		var id string
		var s hostselect.Stats
		if err := rows.Scan(&id, &s.Hosted, &s.Clean); err != nil {
			return nil, fmt.Errorf("read host stats: %w", err)
		}
		out[id] = s
	}
	return out, rows.Err()
}

// HostOf returns the transport of the server an allocation is on and, for a room, its
// host. The tickets routes call it to decide between a client claim and a host claim.
func (p *Pool) HostOf(ctx context.Context, allocationID string) (transportName, hostPlayerID string, err error) {
	if err := ValidateAllocationID(allocationID); err != nil {
		return "", "", err
	}
	err = p.db.QueryRow(ctx, `
		SELECT g.transport, COALESCE(a.host_player_id::text, '')
		FROM allocation a JOIN game_server g ON g.server_id = a.server_id
		WHERE a.allocation_id = $1::text::uuid`, allocationID).Scan(&transportName, &hostPlayerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("read the host of allocation %q: %w", allocationID, err)
	}
	return transportName, hostPlayerID, nil
}

// RoomReport is one room in a relay heartbeat.
type RoomReport struct {
	RoomID           string `json:"room_id"`
	HostAttached     bool   `json:"host_attached"`
	PlayersConnected int    `json:"players_connected"`
}

// RelayReport is the relay's heartbeat body (docs/p2p-wire-contract.md §7.3).
type RelayReport struct {
	RelayID   string       `json:"relay_id"`
	MaxRooms  int          `json:"max_rooms"`
	RoomsFree int          `json:"rooms_free"`
	Rooms     []RoomReport `json:"rooms"`
}

// maxReportedRooms bounds one heartbeat: far above any relay's room cap, low enough that a
// broken relay cannot send an unbounded statement.
const maxReportedRooms = 1000

// ValidateRelayReport checks a heartbeat body against the contract.
func ValidateRelayReport(r RelayReport) error {
	var problems []string
	if !serverIDPattern.MatchString(r.RelayID) {
		problems = append(problems, fmt.Sprintf("relay_id %q must match %s", r.RelayID, serverIDPattern))
	}
	if r.MaxRooms < 0 || r.MaxRooms > 10_000 || r.RoomsFree < 0 || r.RoomsFree > r.MaxRooms {
		problems = append(problems, "max_rooms must be 0..10000 and rooms_free 0..max_rooms")
	}
	if len(r.Rooms) > maxReportedRooms {
		problems = append(problems, fmt.Sprintf("at most %d rooms per heartbeat", maxReportedRooms))
	}
	for i, room := range r.Rooms {
		if !transport.IsRoomID(room.RoomID) {
			problems = append(problems, fmt.Sprintf("rooms[%d].room_id %q is not a room id", i, room.RoomID))
		}
		if room.PlayersConnected < 0 || room.PlayersConnected > transport.MaxRoomPlayers {
			problems = append(problems, fmt.Sprintf("rooms[%d].players_connected must be 0..%d", i, transport.MaxRoomPlayers))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// RoomHeartbeat records a relay's heartbeat and answers which of the listed rooms the
// Allocator no longer holds, so the relay closes them.
//
// Every listed live room has its last_heartbeat and players_connected refreshed, and the
// first non-zero count moves a reserved room to active/busy, exactly as a server heartbeat
// does. Rooms still waiting for their host (reserved) are refreshed whether listed or not —
// the relay learns a room only when its host or a client first knocks — so a live relay keeps
// them alive until the reservation TTL decides. An active room the relay stops listing is not
// refreshed, and the reaper ends it server_dead after the heartbeat timeout.
func (p *Pool) RoomHeartbeat(ctx context.Context, r RelayReport) ([]string, error) {
	if err := ValidateRelayReport(r); err != nil {
		return nil, err
	}
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin relay heartbeat: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO relay_status (relay_id, max_rooms, rooms_free, reported_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (relay_id) DO UPDATE
		SET max_rooms = EXCLUDED.max_rooms, rooms_free = EXCLUDED.rooms_free, reported_at = now()`,
		r.RelayID, r.MaxRooms, r.RoomsFree); err != nil {
		return nil, fmt.Errorf("record relay status: %w", err)
	}

	// Rooms in server_id order: the same lock order every other game_server writer uses.
	rooms := slices.Clone(r.Rooms)
	slices.SortFunc(rooms, func(a, b RoomReport) int { return strings.Compare(a.RoomID, b.RoomID) })
	var ended []string
	for _, room := range rooms {
		var current, state, bound string
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(g.allocation_id::text, ''), g.state, COALESCE(a.proxy_id, '')
			FROM game_server g
			LEFT JOIN allocation a ON a.allocation_id = g.allocation_id
			WHERE g.server_id = $1 AND g.transport = 'p2p_host'
			FOR UPDATE OF g`, room.RoomID).Scan(&current, &state, &bound)
		// A room bound to another proxy lives there (design/39 §3.5): this relay should
		// not hold it, so it is told to close its copy, and its report does not refresh it.
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (state == "dead" || current == "" || (bound != "" && bound != r.RelayID))) {
			ended = append(ended, room.RoomID)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("lock room %q: %w", room.RoomID, err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE game_server SET last_heartbeat = now(), players_connected = $2 WHERE server_id = $1`,
			room.RoomID, int16(room.PlayersConnected)); err != nil {
			return nil, fmt.Errorf("record room heartbeat %q: %w", room.RoomID, err)
		}
		if room.PlayersConnected > 0 && state == "reserved" {
			tag, err := tx.Exec(ctx, `
				UPDATE allocation SET status = 'active'
				WHERE allocation_id = $1::text::uuid AND status = 'reserved'`, current)
			if err != nil {
				return nil, fmt.Errorf("activate room %q: %w", room.RoomID, err)
			}
			if tag.RowsAffected() == 1 {
				if _, err := tx.Exec(ctx, `UPDATE game_server SET state = 'busy' WHERE server_id = $1`, room.RoomID); err != nil {
					return nil, fmt.Errorf("mark room %q busy: %w", room.RoomID, err)
				}
			}
		}
	}

	// Waiting rooms stay alive while a relay reports: the rooms bound to this relay, and
	// the unbound ones any relay may serve. Locked in server_id order like the loop.
	if _, err := tx.Exec(ctx, `
		WITH waiting AS (
			SELECT g.server_id FROM game_server g
			LEFT JOIN allocation a ON a.allocation_id = g.allocation_id
			WHERE g.transport = 'p2p_host' AND g.state = 'reserved'
			  AND (a.proxy_id IS NULL OR a.proxy_id = $1)
			ORDER BY g.server_id
			FOR UPDATE OF g
		)
		UPDATE game_server g SET last_heartbeat = now()
		FROM waiting w WHERE g.server_id = w.server_id`, r.RelayID); err != nil {
		return nil, fmt.Errorf("keep waiting rooms alive: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit relay heartbeat: %w", err)
	}
	return ended, nil
}

// End reasons a relay may report for a room.
const (
	RoomEndedNormally = "ended"
	RoomHostLost      = "host_lost"
)

// RoomEnded ends a room's allocation with reason (ended or host_lost) and retires its row.
// It is idempotent: a room whose allocation already ended is a no-op success. The outbox
// carries the reason to Session or the Matchmaker unchanged.
func (p *Pool) RoomEnded(ctx context.Context, roomID, reason string) error {
	if reason != RoomEndedNormally && reason != RoomHostLost {
		return fmt.Errorf("reason %q must be %s or %s", reason, RoomEndedNormally, RoomHostLost)
	}
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin room end: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var current, transportName string
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(allocation_id::text, ''), transport
		FROM game_server WHERE server_id = $1 FOR UPDATE`, roomID).Scan(&current, &transportName)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock room %q: %w", roomID, err)
	}
	if transportName != transport.P2PHost {
		return ErrNotRoom
	}
	if current != "" {
		if _, err := tx.Exec(ctx, `
			UPDATE allocation
			SET status = 'ended', end_reason = $2, ended_at = now(), callback_pending = true
			WHERE allocation_id = $1::text::uuid AND status IN ('reserved', 'active')`, current, reason); err != nil {
			return fmt.Errorf("end room %q: %w", roomID, err)
		}
	}
	// 'free' becomes 'dead' for a room row (migration 00007): a room is single-use.
	if _, err := tx.Exec(ctx, `
		UPDATE game_server SET state = 'free', allocation_id = NULL, players_connected = 0
		WHERE server_id = $1`, roomID); err != nil {
		return fmt.Errorf("retire room %q: %w", roomID, err)
	}
	return tx.Commit(ctx)
}

// RoomEvent is one thing the relay saw in a room (docs/p2p-wire-contract.md §7.3).
type RoomEvent struct {
	RoomID    string     `json:"room_id"`
	Type      string     `json:"type"`
	PlayerID  string     `json:"player_id,omitempty"`
	At        time.Time  `json:"at"`
	FirstAt   *time.Time `json:"first_at,omitempty"`
	BytesUp   *int64     `json:"bytes_up,omitempty"`
	BytesDown *int64     `json:"bytes_down,omitempty"`
}

// roomEventTypes are the event types the table accepts.
var roomEventTypes = []string{"host_ready", "joined", "left", "host_lost", "host_resumed"}

// MaxRoomEvents is the most events one call may carry.
const MaxRoomEvents = 256

// ValidateRoomEvents checks a batch against the contract.
func ValidateRoomEvents(events []RoomEvent) error {
	if len(events) > MaxRoomEvents {
		return fmt.Errorf("at most %d events per call", MaxRoomEvents)
	}
	for i, e := range events {
		switch {
		case !transport.IsRoomID(e.RoomID):
			return fmt.Errorf("events[%d].room_id %q is not a room id", i, e.RoomID)
		case !slices.Contains(roomEventTypes, e.Type):
			return fmt.Errorf("events[%d].type %q must be one of %s", i, e.Type, strings.Join(roomEventTypes, ", "))
		case e.PlayerID != "" && !uuidPattern.MatchString(e.PlayerID):
			return fmt.Errorf("events[%d].player_id %q is not a UUID", i, e.PlayerID)
		case e.At.IsZero():
			return fmt.Errorf("events[%d].at is required", i)
		case (e.BytesUp != nil && *e.BytesUp < 0) || (e.BytesDown != nil && *e.BytesDown < 0):
			return fmt.Errorf("events[%d] byte counts must not be negative", i)
		}
	}
	return nil
}

// RecordRoomEvents appends a batch. Each event is stamped with the room's current
// allocation, NULL when the room is unknown, so a late event is still kept.
func (p *Pool) RecordRoomEvents(ctx context.Context, events []RoomEvent) error {
	if err := ValidateRoomEvents(events); err != nil {
		return err
	}
	if len(events) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, e := range events {
		batch.Queue(`
			INSERT INTO room_event (room_id, allocation_id, type, player_id, at, first_at, bytes_up, bytes_down)
			VALUES ($1,
			        (SELECT a.allocation_id FROM allocation a WHERE a.server_id = $1
			         ORDER BY a.created_at DESC LIMIT 1),
			        $2, NULLIF($3, '')::uuid, $4, $5, $6, $7)`,
			e.RoomID, e.Type, strings.ToLower(e.PlayerID), e.At, e.FirstAt, e.BytesUp, e.BytesDown)
	}
	if err := p.db.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("record room events: %w", err)
	}
	return nil
}
