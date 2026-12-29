// Package pool is the Allocator's game-server registry: the set of servers a party
// can be placed on and the lifecycle of the allocation each one holds.
//
// A game server owns its row in game_server. It registers to create or reset that row,
// then heartbeats to prove it is alive; the Allocator writes allocation rows when a
// party takes a server, and this package reads and ends them when a server restarts or
// dies. Every timestamp is taken from Postgres's now() rather than the Go clock,
// because several Allocator instances may share one database and must agree on what
// "stale" means.
//
// This package deliberately knows nothing about HTTP: it returns typed values and
// exported sentinel errors, and the api package turns those into status codes. That is
// what lets the registry logic be tested without a listener and the HTTP mapping be
// tested without a database.
package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// The api layer maps these to status codes with errors.Is, so they are plain sentinel
// values rather than types carrying detail the client must not see.
var (
	// ErrNotRegistered means the server has no row at all, or its row is dead and
	// must be registered again before it can heartbeat. Registration is the only
	// thing that revives a dead row.
	ErrNotRegistered = errors.New("game server is not registered")

	// ErrAllocationMismatch means the allocation a server reported ended is not the
	// one it is currently holding and did not previously hold, so the report cannot
	// be trusted.
	ErrAllocationMismatch = errors.New("allocation does not belong to this server")
)

// serverIDPattern mirrors the CHECK constraint on game_server.server_id. Validating in
// Go as well lets the API answer 400 with a named field before touching Postgres, and
// means a caller gets one clear rejection instead of a constraint-violation log.
var serverIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// uuidPattern is a syntactic UUID check for request bodies. Postgres normalizes UUIDs
// itself, so this only has to decide "is this a UUID at all"; the store compares it as
// a uuid, not as text, and so is case-insensitive.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const (
	// minCapacity and maxCapacity mirror the game_server.capacity CHECK.
	minCapacity = 1
	maxCapacity = 64

	// maxPlayersConnected is deliberately looser than maxCapacity. The wire contract
	// accepts 0..1000 regardless of the server's advertised capacity, because a
	// server that has just taken a full party can report the count before the
	// Allocator's view of capacity catches up; the database only requires the count
	// to be non-negative.
	maxPlayersConnected = 1000
)

// Registration is a game server's register request. Its json tags are the wire field
// names, so the api package can decode straight into it and both packages share one
// definition of the payload.
//
// Transport names the module that serves a placement on this server (design/22 §3.3),
// and it is per record rather than per pool because a room server is a particular server:
// one Allocator serves proxied servers and room servers side by side, and a deployment
// that serves both must not have to run two Allocators. An empty Transport is otomo-udp,
// which is what every server that registered before this field existed meant.
//
// Endpoint is that transport's target — for photon the room server's host and port
// triple; otomo-udp has none, because the proxy's address is deployment configuration.
type Registration struct {
	ServerID     string            `json:"server_id"`
	InternalAddr string            `json:"internal_addr"`
	Capacity     int               `json:"capacity"`
	Transport    string            `json:"transport,omitempty"`
	Endpoint     *transport.Target `json:"endpoint,omitempty"`
}

// Assignment is the live allocation a heartbeating server currently holds. It is nil
// when the server has none, which the API renders as JSON null rather than omitting
// the key, so a caller always has an allocation field to branch on. LeaderID is the
// party leader Session named when it reserved the server, or null when it named none;
// the game server makes that player its lobby host.
type Assignment struct {
	AllocationID string    `json:"allocation_id"`
	PlayerIDs    []string  `json:"player_ids"`
	LeaderID     *string   `json:"leader_id"`
	ExpiresAt    time.Time `json:"expires_at"`
	// MatchID is the Matchmaker's match id for a match allocation, omitted for a party one. The game
	// server reports a finished match to Economy under it.
	MatchID *string `json:"match_id,omitempty"`
}

// ServerInfo is one live server as the Gameplay Proxy needs it: which server it is, the
// address to forward a player's UDP traffic to, its state so the proxy can tell a server
// that can accept a new player from one already held, and the transport that serves it so
// the proxy can skip the ones it is not. Its json tags are the wire field names, so the
// api package can render it straight out.
type ServerInfo struct {
	ServerID     string `json:"server_id" db:"server_id"`
	InternalAddr string `json:"internal_addr" db:"internal_addr"`
	State        string `json:"state" db:"state"`
	Transport    string `json:"transport" db:"transport"`
	// Room is set on a p2p_host room only (docs/p2p-wire-contract.md §7.3).
	Room *RoomInfo `json:"room,omitempty" db:"-"`
}

// RoomInfo is what the relay needs to know about a room: the allocation, the host whose
// claim may open the host leg, and how many client slots the room has.
type RoomInfo struct {
	AllocationID string `json:"allocation_id"`
	HostPlayerID string `json:"host_player_id"`
	MaxSlots     int    `json:"max_slots"`
}

// ReleaseReport is the optional release state a game server adds to its heartbeat. A
// pointer field is nil when the server did not send the key, which is how an older server
// that reports only players_connected stays valid; an empty string is a report of "none"
// (docs_staged_release_id is empty whenever nothing is staged). Its json tags are the wire
// field names.
type ReleaseReport struct {
	Build               *string `json:"build"`
	ConfigRelease       *string `json:"config_release"`
	DocsReleaseID       *string `json:"docs_release_id"`
	DocsStagedReleaseID *string `json:"docs_staged_release_id"`
}

// Present reports whether the heartbeat carried any release field at all. A heartbeat
// that carried none leaves the stored release columns untouched.
func (r ReleaseReport) Present() bool {
	return r.Build != nil || r.ConfigRelease != nil || r.DocsReleaseID != nil || r.DocsStagedReleaseID != nil
}

// maxReleaseFieldLen bounds each release string, mirroring the migration's CHECKs.
const maxReleaseFieldLen = 128

// releaseFieldPattern is the alphabet of an image tag, a digest reference or a release id:
// letters, digits and . _ : / @ + -, starting with a letter or digit. It keeps control
// characters, spaces and markup out of a value the admin UI later renders.
var releaseFieldPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$`)

// ValidateReleaseReport checks each present field, naming every offender. Empty is valid
// for all four: it is how a server says "nothing staged" or "no build stamp".
func ValidateReleaseReport(r ReleaseReport) error {
	var problems []string
	for _, f := range []struct {
		name  string
		value *string
	}{
		{"build", r.Build},
		{"config_release", r.ConfigRelease},
		{"docs_release_id", r.DocsReleaseID},
		{"docs_staged_release_id", r.DocsStagedReleaseID},
	} {
		if f.value == nil || *f.value == "" {
			continue
		}
		if len(*f.value) > maxReleaseFieldLen {
			problems = append(problems, fmt.Sprintf("%s must be at most %d characters", f.name, maxReleaseFieldLen))
			continue
		}
		if !releaseFieldPattern.MatchString(*f.value) {
			problems = append(problems, fmt.Sprintf("%s must match %s", f.name, releaseFieldPattern))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// ServerStatus is one non-dead server as staff see it: the registry row plus the release
// state the server last reported. The release strings and ReportedAt are null until a
// heartbeat carries them, and a restart (re-registration) clears them again. Its json tags
// are the wire field names of GET /internal/servers/status.
type ServerStatus struct {
	ServerID            string     `json:"server_id" db:"server_id"`
	InternalAddr        string     `json:"internal_addr" db:"internal_addr"`
	State               string     `json:"state" db:"state"`
	Transport           string     `json:"transport" db:"transport"`
	Capacity            int        `json:"capacity" db:"capacity"`
	PlayersConnected    int        `json:"players_connected" db:"players_connected"`
	RegisteredAt        time.Time  `json:"registered_at" db:"registered_at"`
	LastHeartbeat       time.Time  `json:"last_heartbeat" db:"last_heartbeat"`
	Build               *string    `json:"build" db:"build"`
	ConfigRelease       *string    `json:"config_release" db:"config_release"`
	DocsReleaseID       *string    `json:"docs_release_id" db:"docs_release_id"`
	DocsStagedReleaseID *string    `json:"docs_staged_release_id" db:"docs_staged_release_id"`
	ReportedAt          *time.Time `json:"reported_at" db:"reported_at"`
}

// Pool is the registry, backed by a shared pgx pool. Build it once with New; it holds
// no state of its own and is safe for concurrent use.
type Pool struct {
	db *pgxpool.Pool
	// timings are the durations Allocate compares against the database clock. They
	// live on the registry rather than being passed per call because a reservation's
	// eligibility and lifetime are properties of this deployment, not of a request.
	timings Timings

	// p2p is the peer-hosted room configuration; the zero value has no selector, and a
	// room reservation then refuses with ErrNoHost. main sets it with WithP2P only when
	// ALLOCATOR_P2P_ENABLED is true.
	p2p P2PConfig

	// region is where a placement is made when the request names none (WithRegion), and
	// so where the proxy pick looks for registered proxies.
	region string
}

// New returns a registry backed by db. The pool is not owned: the caller that built it
// is responsible for closing it. t supplies the heartbeat timeout and reservation TTL
// the allocation path uses; the reaper keeps taking its timeout as an argument because
// it is driven by the run loop rather than by a request.
func New(db *pgxpool.Pool, t Timings) *Pool {
	return &Pool{db: db, timings: t}
}

// ValidateRegistration checks a register payload against the wire contract, returning an
// error that names every offending field. It is exported so the API can reject a bad
// request before opening a transaction and so tests can cover every case without a
// database.
//
// Problems are collected rather than returned one at a time, in the style of
// OPS_SERVICE_KEY_PATHS: a registration is made once at a server's start-up, so a start-up
// that names one problem per restart is a slow way to configure a container. The
// transport's own rules are part of this — an unknown transport name and a room server
// with no port are registration errors, not join-time surprises.
//
// internal_addr is required of otomo-udp only. It is the address the Gameplay Proxy dials,
// and a transport the proxy is not in has nothing for it to dial; requiring it there would
// force a room server to invent an address that nothing reads.
func ValidateRegistration(reg Registration) error {
	var problems []string

	if !serverIDPattern.MatchString(reg.ServerID) {
		problems = append(problems, fmt.Sprintf("server_id %q must be 1-63 characters matching %s", reg.ServerID, serverIDPattern))
	}
	// A room id names a peer-hosted room's row, which the Allocator owns; a registration
	// under one would reset a live room and re-label its transport.
	if transport.IsRoomID(reg.ServerID) {
		problems = append(problems, fmt.Sprintf("server_id %q is reserved for peer-hosted rooms (room- and 32 hex digits)", reg.ServerID))
	}
	// An unknown transport needs no address check: it is refused below, and a second
	// message about a field of a transport that does not exist is noise.
	if usesProxy(reg.Transport) {
		if err := validateInternalAddr(reg.InternalAddr); err != nil {
			problems = append(problems, err.Error())
		}
	}
	if reg.Capacity < minCapacity || reg.Capacity > maxCapacity {
		problems = append(problems, fmt.Sprintf("capacity %d must be between %d and %d", reg.Capacity, minCapacity, maxCapacity))
	}
	if err := transport.Validate(reg.Transport, reg.Endpoint); err != nil {
		problems = append(problems, err.Error())
	}

	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// usesProxy reports whether a record's transport is one the Gameplay Proxy carries. An
// empty name is otomo-udp, and so is a name this build does not serve: the unknown-name
// case is refused by transport.Validate, and answering "yes" here keeps this function from
// claiming a transport it has never heard of has no address requirement.
func usesProxy(name string) bool {
	return name == "" || name == transport.UDP
}

// ValidatePlayersConnected checks a heartbeat's player count. The upper bound is the
// wire's 1000, not the server's capacity, so a heartbeat is never rejected for
// reporting more players than the server advertised.
func ValidatePlayersConnected(n int) error {
	if n < 0 || n > maxPlayersConnected {
		return fmt.Errorf("players_connected %d must be between 0 and %d", n, maxPlayersConnected)
	}
	return nil
}

// ValidateAllocationID checks that a reported allocation id is a UUID. The store
// compares it as a uuid, so a non-UUID would otherwise surface as a database error
// rather than a clean 400.
func ValidateAllocationID(id string) error {
	if !uuidPattern.MatchString(id) {
		return fmt.Errorf("allocation_id %q is not a UUID", id)
	}
	return nil
}

// validateInternalAddr enforces host:port with a usable port. A host is required —
// ":8080" is dialable in Go but names no game server — and the port must be in range,
// because handing a player an unroutable address is worse than rejecting the
// registration up front.
func validateInternalAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("internal_addr %q is not host:port: %v", addr, err)
	}
	if host == "" {
		return fmt.Errorf("internal_addr %q has an empty host", addr)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("internal_addr %q has a non-numeric port", addr)
	}
	if n < 1 || n > 65535 {
		return fmt.Errorf("internal_addr %q port %d must be between 1 and 65535", addr, n)
	}
	return nil
}

// Register creates or resets a game server's row in one transaction.
//
// Re-registering means the process restarted: its address and capacity may have
// changed, and any allocation it still held is dead because the process that held it
// is gone. So a live allocation is ended with server_restarted and the server is
// written back as free, at now(), which is also the clock the heartbeats and the
// reaper compare against.
func (p *Pool) Register(ctx context.Context, reg Registration) error {
	if err := ValidateRegistration(reg); err != nil {
		return err
	}

	tx, err := p.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin register transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the existing row, if any, so a concurrent register or heartbeat cannot
	// interleave between ending the old allocation and writing the new row.
	var locked string
	err = tx.QueryRow(ctx, `SELECT server_id FROM game_server WHERE server_id = $1 FOR UPDATE`, reg.ServerID).Scan(&locked)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("lock game server %q: %w", reg.ServerID, err)
	}

	// A restart is the one event that invalidates an allocation without the game
	// server reporting it: the old process is gone, so a reserved or active hold on
	// it is dead. callback_pending puts it in the outbox, which tells its owner: Session for
	// a party allocation, the Matchmaker for a match one.
	if _, err := tx.Exec(ctx, `
		UPDATE allocation a
		SET status = 'ended',
		    end_reason = 'server_restarted',
		    ended_at = now(),
		    callback_pending = true
		FROM game_server g
		WHERE g.server_id = $1
		  AND a.allocation_id = g.allocation_id
		  AND a.status IN ('reserved', 'active')`, reg.ServerID); err != nil {
		return fmt.Errorf("end allocation of restarted game server %q: %w", reg.ServerID, err)
	}

	transportName, host, master, game, name, room := recordColumns(reg)

	if _, err := tx.Exec(ctx, `
		INSERT INTO game_server (
			server_id, internal_addr, capacity, transport,
			room_host, room_master_port, room_game_port, room_name_port, room,
			state, allocation_id, players_connected, registered_at, last_heartbeat
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'free', NULL, 0, now(), now())
		ON CONFLICT (server_id) DO UPDATE SET
			internal_addr     = EXCLUDED.internal_addr,
			capacity          = EXCLUDED.capacity,
			transport         = EXCLUDED.transport,
			room_host         = EXCLUDED.room_host,
			room_master_port  = EXCLUDED.room_master_port,
			room_game_port    = EXCLUDED.room_game_port,
			room_name_port    = EXCLUDED.room_name_port,
			room              = EXCLUDED.room,
			state             = 'free',
			allocation_id     = NULL,
			players_connected = 0,
			registered_at     = now(),
			last_heartbeat    = now(),
			build                  = NULL,
			config_release         = NULL,
			docs_release_id        = NULL,
			docs_staged_release_id = NULL,
			reported_at            = NULL`,
		reg.ServerID, reg.InternalAddr, int16(reg.Capacity), transportName,
		host, master, game, name, room); err != nil {
		return fmt.Errorf("upsert game server %q: %w", reg.ServerID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit register for %q: %w", reg.ServerID, err)
	}
	return nil
}

// recordColumns splits a registration into the game_server columns its transport needs.
// A record whose transport names no target writes NULLs rather than zeroes, so a row's
// room_* columns mean "a room server named these" and never "the ports were unset".
// Validation has already refused a target on a proxied record, so this also cannot write
// an endpoint for one.
func recordColumns(reg Registration) (name string, host *string, masterPort, gamePort, namePort *int32, room *string) {
	name = reg.Transport
	if name == "" {
		name = transport.UDP
	}
	if name != transport.Photon || reg.Endpoint == nil {
		return name, nil, nil, nil, nil, nil
	}
	master, game, lookup := int32(reg.Endpoint.Ports.Master), int32(reg.Endpoint.Ports.Game), int32(reg.Endpoint.Ports.Name)
	return name, &reg.Endpoint.Host, &master, &game, &lookup, optional(reg.Endpoint.Room)
}

// optional turns "" into a NULL and anything else into a pointer. An unnamed room is the
// common case — the room server creates rooms per match — and it must read as "not set"
// rather than as a room with an empty name.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ListServers returns every server not in state dead, ordered by server_id.
//
// The Gameplay Proxy routes on the ticket's srv claim, so it needs the internal_addr
// the matching server registered with. Servers register and restart at any time, so the
// proxy refreshes this list on a short period and whenever a ticket names a server it
// does not know. Dead servers are left out because the proxy must not forward a
// player's traffic to a process the reaper has already removed. Transport travels with
// each entry so the proxy can leave out the servers it is not the transport for, instead
// of forwarding to an internal address that means nothing for them. The pool is a fixed,
// small set, so the whole list is returned and there is no paging.
func (p *Pool) ListServers(ctx context.Context) ([]ServerInfo, error) {
	// A room carries its allocation, host and slot count: the relay checks a host claim's
	// sub against the host and caps the room's client legs at max_slots.
	rows, err := p.db.Query(ctx, `
		SELECT g.server_id, g.internal_addr, g.state, g.transport,
		       COALESCE(a.allocation_id::text, ''), COALESCE(a.host_player_id::text, ''),
		       COALESCE(a.player_count, cardinality(a.player_ids), 0)::int
		FROM game_server g
		LEFT JOIN allocation a ON a.allocation_id = g.allocation_id AND g.transport = 'p2p_host'
		WHERE g.state <> 'dead'
		ORDER BY g.server_id`)
	if err != nil {
		return nil, fmt.Errorf("list game servers: %w", err)
	}
	defer rows.Close()
	var servers []ServerInfo
	for rows.Next() {
		var s ServerInfo
		var allocationID, host string
		var players int
		if err := rows.Scan(&s.ServerID, &s.InternalAddr, &s.State, &s.Transport, &allocationID, &host, &players); err != nil {
			return nil, fmt.Errorf("list game servers: %w", err)
		}
		if s.Transport == transport.P2PHost && host != "" {
			s.Room = &RoomInfo{AllocationID: allocationID, HostPlayerID: host, MaxSlots: min(players-1, transport.MaxRoomPlayers-1)}
		}
		servers = append(servers, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list game servers: %w", err)
	}
	if servers == nil {
		servers = []ServerInfo{}
	}
	return servers, nil
}

// releaseValue stores an absent or empty release field as NULL.
func releaseValue(v *string) *string {
	if v == nil || *v == "" {
		return nil
	}
	return v
}

// ListServerStatus returns every server not in state dead with the release state it last
// reported, ordered by server_id. It backs the staff view of which servers have pulled the
// newest release; the Gameplay Proxy keeps using ListServers.
func (p *Pool) ListServerStatus(ctx context.Context) ([]ServerStatus, error) {
	rows, err := p.db.Query(ctx, `
		SELECT server_id, internal_addr, state, transport, capacity::int AS capacity,
		       players_connected::int AS players_connected, registered_at, last_heartbeat,
		       build, config_release, docs_release_id, docs_staged_release_id, reported_at
		FROM game_server
		WHERE state <> 'dead'
		ORDER BY server_id`)
	if err != nil {
		return nil, fmt.Errorf("list game server status: %w", err)
	}
	servers, err := pgx.CollectRows(rows, pgx.RowToStructByName[ServerStatus])
	if err != nil {
		return nil, fmt.Errorf("list game server status: %w", err)
	}
	return servers, nil
}

// Heartbeat records that a server is alive and returns the allocation it currently
// holds, or nil when it holds none.
//
// A dead server is reported as not registered rather than revived: only a fresh
// registration may bring it back, so a heartbeat cannot race the reaper and resurrect
// a server whose allocations were already ended. The first time a reserved server
// reports players, both sides move to active/busy, which is the signal the Allocator
// uses to stop counting the hold as merely reserved.
func (p *Pool) Heartbeat(ctx context.Context, serverID string, playersConnected int) (*Assignment, error) {
	return p.HeartbeatRelease(ctx, serverID, playersConnected, ReleaseReport{})
}

// HeartbeatRelease is Heartbeat for a server that also reports what release it holds.
// When the report carries no field at all it behaves exactly like Heartbeat and the stored
// release columns are left as they were; otherwise all four columns are replaced by the
// report (an absent or empty field becomes NULL) and reported_at is set, so a field a
// server stops sending does not keep a stale value.
func (p *Pool) HeartbeatRelease(ctx context.Context, serverID string, playersConnected int, rel ReleaseReport) (*Assignment, error) {
	if err := ValidateReleaseReport(rel); err != nil {
		return nil, err
	}
	// A room's liveness is the relay's to report (RoomHeartbeat), never a game server's.
	if transport.IsRoomID(serverID) {
		return nil, ErrNotRegistered
	}
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin heartbeat transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var current, state string
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(allocation_id::text, ''), state
		FROM game_server
		WHERE server_id = $1
		FOR UPDATE`, serverID).Scan(&current, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotRegistered
	}
	if err != nil {
		return nil, fmt.Errorf("lock game server %q: %w", serverID, err)
	}
	if state == "dead" {
		return nil, ErrNotRegistered
	}

	// The heartbeat is recorded even when the server holds nothing: last_heartbeat is
	// what keeps the reaper away, and players_connected is the count the next
	// allocation decision sees.
	if _, err := tx.Exec(ctx, `
		UPDATE game_server
		SET last_heartbeat = now(), players_connected = $2
		WHERE server_id = $1`, serverID, int16(playersConnected)); err != nil {
		return nil, fmt.Errorf("record heartbeat for %q: %w", serverID, err)
	}
	if rel.Present() {
		if _, err := tx.Exec(ctx, `
			UPDATE game_server
			SET build = $2, config_release = $3, docs_release_id = $4,
			    docs_staged_release_id = $5, reported_at = now()
			WHERE server_id = $1`, serverID,
			releaseValue(rel.Build), releaseValue(rel.ConfigRelease),
			releaseValue(rel.DocsReleaseID), releaseValue(rel.DocsStagedReleaseID)); err != nil {
			return nil, fmt.Errorf("record release report for %q: %w", serverID, err)
		}
	}

	var assignment *Assignment
	if current != "" {
		var a Assignment
		var status string
		err = tx.QueryRow(ctx, `
			SELECT allocation_id::text, player_ids::text[], leader_id::text, expires_at, status, match_id::text
			FROM allocation
			WHERE allocation_id = $1::text::uuid
			FOR UPDATE`, current).Scan(&a.AllocationID, &a.PlayerIDs, &a.LeaderID, &a.ExpiresAt, &status, &a.MatchID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// The pointer is dangling. This should not happen, but failing the
			// heartbeat would take a healthy server out of the pool over a bookkeeping
			// bug, so it is treated as "no allocation" instead.
		case err != nil:
			return nil, fmt.Errorf("read allocation %q: %w", current, err)
		default:
			if status == "reserved" && playersConnected > 0 {
				if _, err := tx.Exec(ctx, `UPDATE allocation SET status = 'active' WHERE allocation_id = $1::text::uuid`, current); err != nil {
					return nil, fmt.Errorf("activate allocation %q: %w", current, err)
				}
				if _, err := tx.Exec(ctx, `UPDATE game_server SET state = 'busy' WHERE server_id = $1`, serverID); err != nil {
					return nil, fmt.Errorf("mark game server %q busy: %w", serverID, err)
				}
				status = "active"
			}
			if status == "reserved" || status == "active" {
				assignment = &a
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit heartbeat for %q: %w", serverID, err)
	}
	return assignment, nil
}

// Ended frees a server when its game server reports the allocation is over.
//
// It is idempotent for the allocation the server actually held: a retry after a lost
// response finds the allocation already ended and is a no-op success. An allocation
// that is neither the server's current hold nor one of its ended holds is a mismatch,
// which is the signal that the report was forged or stale enough not to trust.
func (p *Pool) Ended(ctx context.Context, serverID, allocationID string) error {
	// A room is ended by the relay (RoomEnded), never on a game server's key.
	if transport.IsRoomID(serverID) {
		return ErrNotRegistered
	}
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin ended transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Ask Postgres whether it is the current allocation rather than comparing the
	// text ourselves: the id column is a uuid, so its canonical spelling is
	// lowercase and a client may send any case.
	var isCurrent bool
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(allocation_id = $2::text::uuid, false)
		FROM game_server
		WHERE server_id = $1
		FOR UPDATE`, serverID, allocationID).Scan(&isCurrent)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotRegistered
	}
	if err != nil {
		return fmt.Errorf("lock game server %q: %w", serverID, err)
	}

	if isCurrent {
		if _, err := tx.Exec(ctx, `
			UPDATE allocation
			SET status = 'ended',
			    end_reason = 'ended',
			    ended_at = now(),
			    callback_pending = true
			WHERE allocation_id = $1::text::uuid
			  AND status IN ('reserved', 'active')`, allocationID); err != nil {
			return fmt.Errorf("end allocation %q: %w", allocationID, err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE game_server
			SET state = 'free', allocation_id = NULL, players_connected = 0
			WHERE server_id = $1`, serverID); err != nil {
			return fmt.Errorf("free game server %q: %w", serverID, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit ended for %q: %w", serverID, err)
		}
		return nil
	}

	// Not the server's current allocation. It may still be one the server held
	// earlier and already ended, which is the retry path; anything else is a
	// mismatch.
	var status string
	err = tx.QueryRow(ctx, `
		SELECT status
		FROM allocation
		WHERE allocation_id = $1::text::uuid AND server_id = $2`, allocationID, serverID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAllocationMismatch
	}
	if err != nil {
		return fmt.Errorf("look up allocation %q: %w", allocationID, err)
	}
	if status != "ended" && status != "expired" {
		return ErrAllocationMismatch
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit ended retry for %q: %w", serverID, err)
	}
	return nil
}

// ReapDead marks every server whose last heartbeat predates now() - heartbeatTimeout
// as dead, ends each live allocation it held, and returns how many servers were
// reaped.
//
// The whole sweep is one statement, so it sees one snapshot and cannot half-apply: a
// server cannot be marked dead before the allocation it held is ended. The comparison
// uses Postgres's now(), not the Go clock, so two Allocator instances with skewed
// clocks reap the same set. heartbeatTimeout is passed as seconds to make_interval
// rather than as a duration, avoiding any dependency on how the driver encodes
// intervals.
//
// The stale servers are locked in server_id order, as ExpireReservations locks its
// servers, so two Allocator instances reaping at once queue on the same first row
// instead of each holding a row the other wants and deadlocking
// (design/38-replica-audit.md, allocator). The second one re-checks each row once the
// first commits and skips the servers it already marked dead.
func (p *Pool) ReapDead(ctx context.Context, heartbeatTimeout time.Duration) (int, error) {
	const reap = `
		WITH stale AS (
			SELECT server_id, allocation_id
			FROM game_server
			WHERE state <> 'dead'
			  AND last_heartbeat < now() - make_interval(secs => $1)
			ORDER BY server_id
			FOR UPDATE
		),
		-- ended is deliberately not read by the final SELECT: Postgres runs a
		-- data-modifying CTE to completion whether or not anything references it, and
		-- leaving it unreferenced keeps the allocation update independent of the
		-- server update's row set.
		ended AS (
			UPDATE allocation a
			SET status = 'ended',
			    end_reason = 'server_dead',
			    ended_at = now(),
			    callback_pending = true
			FROM stale s
			WHERE a.allocation_id = s.allocation_id
			  AND a.status IN ('reserved', 'active')
			RETURNING a.allocation_id
		),
		reaped AS (
			UPDATE game_server g
			SET state = 'dead', allocation_id = NULL, players_connected = 0
			FROM stale s
			WHERE g.server_id = s.server_id
			RETURNING g.server_id
		)
		SELECT count(*) FROM reaped`

	var n int
	if err := p.db.QueryRow(ctx, reap, heartbeatTimeout.Seconds()).Scan(&n); err != nil {
		return 0, fmt.Errorf("reap dead game servers: %w", err)
	}
	return n, nil
}

// ExpireReservations expires every reservation whose TTL has passed and frees the
// server it was holding, returning how many allocations expired.
//
// A reservation exists only long enough for the party to connect, so once expires_at
// has passed the hold is dead whether or not the game server noticed. The whole sweep
// is one statement, like ReapDead: the expired allocations and the servers they held
// move together in one snapshot, so a server cannot be freed while its allocation is
// still counted as live, or the reverse.
//
// The due allocations are locked FOR UPDATE. That is the race with Heartbeat, which
// activates a reserved allocation the first time its server reports players: if the
// heartbeat commits first, READ COMMITTED re-checks this statement's WHERE against the
// new row and drops it from the set, so the activation wins. If expiry commits first,
// the heartbeat sees an expired allocation and reports no assignment.
//
// The final SELECT counts the expired allocations, not the freed servers: a reservation
// whose server has since re-registered and taken a different hold still expires, but its
// server is left alone because it no longer points at this allocation.
func (p *Pool) ExpireReservations(ctx context.Context) (int, error) {
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin expiry transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock order is game_server, then allocation: the same as Heartbeat, Register,
	// Ended and ReapDead, so expiry can never deadlock with them. Servers are locked
	// in server_id order so two Allocator instances expiring at once cannot deadlock
	// with each other either. A heartbeat that activates one of these reservations
	// first makes the re-checked row drop out (state is no longer 'reserved').
	if _, err := tx.Exec(ctx, `
		SELECT g.server_id
		FROM game_server g
		JOIN allocation a ON a.allocation_id = g.allocation_id
		WHERE g.state = 'reserved'
		  AND a.status = 'reserved'
		  AND a.expires_at < now()
		ORDER BY g.server_id
		FOR UPDATE OF g`); err != nil {
		return 0, fmt.Errorf("lock servers with expired reservations: %w", err)
	}

	// Every overdue reservation, including one no server points at any more.
	rows, err := tx.Query(ctx, `
		UPDATE allocation
		SET status = 'expired',
		    end_reason = 'expired',
		    ended_at = now(),
		    callback_pending = true
		WHERE status = 'reserved'
		  AND expires_at < now()
		RETURNING allocation_id::text`)
	if err != nil {
		return 0, fmt.Errorf("expire reservations: %w", err)
	}
	expired, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("expire reservations: %w", err)
	}
	if len(expired) == 0 {
		return 0, nil
	}

	// Frees only a server still pointing at the reservation it was held for. A server
	// that re-registered in between points elsewhere (or at nothing) and is no longer
	// 'reserved', so it is left alone.
	if _, err := tx.Exec(ctx, `
		UPDATE game_server
		SET state = 'free', allocation_id = NULL, players_connected = 0
		WHERE allocation_id = ANY($1::text[]::uuid[])
		  AND state = 'reserved'`, expired); err != nil {
		return 0, fmt.Errorf("free servers of expired reservations: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit expiry: %w", err)
	}
	return len(expired), nil
}

// RunReaper calls ReapDead every interval until ctx is done, logging what it found.
//
// A reaping error must not stop the loop: the most likely cause is a brief database
// outage, and the next tick is the retry. The loop also does not report the final
// reap's context cancellation as an error, because that is the normal shutdown path.
// Each tick reaps dead servers first and then expires stale reservations, so a server
// that died mid-reservation is ended by the reap rather than double-processed. The
// successful reap and expiry counts are recorded in m, which may be nil.
func (p *Pool) RunReaper(ctx context.Context, interval, heartbeatTimeout time.Duration, m *metrics.Metrics, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := p.ReapDead(ctx, heartbeatTimeout)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Error("reaping dead game servers failed", slog.Any("error", err))
				continue
			}
			m.RecordReaped(metrics.KindDead, n)
			if n > 0 {
				log.Info("reaped dead game servers", slog.Int("count", n))
			}

			expired, err := p.ExpireReservations(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Error("expiring reservations failed", slog.Any("error", err))
				continue
			}
			m.RecordReaped(metrics.KindExpired, expired)
			if expired > 0 {
				log.Info("expired reservations", slog.Int("count", expired))
			}
		}
	}
}
