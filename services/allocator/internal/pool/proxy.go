// The gameplay proxy registry (design/39-proxy-fleet-and-event-fanout.md §3).
//
// A proxy that runs with PROXY_ID reports itself every few seconds: its region, the public
// address players dial, its session capacity and load, whether it relays peer-hosted rooms
// and whether it is draining. A reservation of a proxied transport then binds the
// allocation to one healthy proxy of its region, the least loaded, and the descriptor and
// every ticket minted for that allocation name it. That proxy refuses a ticket naming
// another, so a ticket is only valid at one proxy, and that proxy's in-memory jti guard is
// the whole replay guard: no UDP load balancer and no shared replay store are needed.
//
// A region with no healthy registered proxy is served the way every deployment was before
// the registry: no binding, and the configured ALLOCATOR_PUBLIC_ADDRESS in the descriptor.
// A deployment with one proxy and no PROXY_ID therefore behaves exactly as it did.
package pool

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// DefaultRegion is the region of a pool that was given none, and the Allocator's default.
const DefaultRegion = "default"

// regionPattern is the gameplay_proxy.region CHECK, and ALLOCATOR_REGION's rule.
var regionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// maxProxyAddress is the longest public address a proxy may report: a DNS name.
const maxProxyAddress = 253

// ProxyReport is one proxy heartbeat (POST /internal/proxies/heartbeat).
type ProxyReport struct {
	ProxyID string `json:"proxy_id"`
	Region  string `json:"region"`
	// Address and Port are what players dial: the proxy's public address, not its
	// container address.
	Address string `json:"address"`
	Port    int    `json:"port"`
	// MaxSessions is the proxy's PROXY_MAX_SESSIONS; Sessions the live sessions now.
	MaxSessions int `json:"max_sessions"`
	Sessions    int `json:"sessions"`
	// Relay is true when the proxy runs relay mode and may carry peer-hosted rooms. Its
	// room capacity is in its relay heartbeat (relay_status, keyed by the same id).
	Relay bool `json:"relay"`
	// Draining takes the proxy out of new placements; live ones keep it.
	Draining bool `json:"draining"`
}

// hostnamePattern is a DNS name: dot-separated labels of letters, digits and inner dashes.
var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

// validProxyAddress reports whether a is something a client can dial with a separate port:
// an IPv4 or IPv6 address without brackets, or a host name.
func validProxyAddress(a string) bool {
	if a == "" || len(a) > maxProxyAddress {
		return false
	}
	if net.ParseIP(a) != nil {
		return true
	}
	return hostnamePattern.MatchString(a)
}

// ValidateProxyReport checks a heartbeat body, naming every problem at once.
func ValidateProxyReport(r ProxyReport) error {
	var problems []string
	if !serverIDPattern.MatchString(r.ProxyID) {
		problems = append(problems, fmt.Sprintf("proxy_id %q must match %s", r.ProxyID, serverIDPattern))
	}
	if !regionPattern.MatchString(r.Region) {
		problems = append(problems, fmt.Sprintf("region %q must match %s", r.Region, regionPattern))
	}
	if !validProxyAddress(r.Address) {
		problems = append(problems, fmt.Sprintf("address %q must be a host name or IP address", r.Address))
	}
	if r.Port < transport.MinPort || r.Port > transport.MaxPort {
		problems = append(problems, fmt.Sprintf("port %d must be between %d and %d", r.Port, transport.MinPort, transport.MaxPort))
	}
	if r.MaxSessions < 1 || r.MaxSessions > 1_000_000 || r.Sessions < 0 || r.Sessions > 1_000_000 {
		problems = append(problems, "max_sessions must be 1..1000000 and sessions 0..1000000")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// ProxyHeartbeat records a proxy's report. The first report inserts the row; every later
// one replaces what it says and refreshes reported_at.
func (p *Pool) ProxyHeartbeat(ctx context.Context, r ProxyReport) error {
	if err := ValidateProxyReport(r); err != nil {
		return err
	}
	if _, err := p.db.Exec(ctx, `
		INSERT INTO gameplay_proxy (proxy_id, region, public_address, public_port, max_sessions, sessions, relay, draining)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (proxy_id) DO UPDATE
		SET region = EXCLUDED.region, public_address = EXCLUDED.public_address,
		    public_port = EXCLUDED.public_port, max_sessions = EXCLUDED.max_sessions,
		    sessions = EXCLUDED.sessions, relay = EXCLUDED.relay, draining = EXCLUDED.draining,
		    reported_at = now()`,
		r.ProxyID, r.Region, r.Address, r.Port, r.MaxSessions, r.Sessions, r.Relay, r.Draining); err != nil {
		return fmt.Errorf("record proxy heartbeat %q: %w", r.ProxyID, err)
	}
	return nil
}

// ProxyInfo is one registered proxy as GET /internal/proxies answers it.
type ProxyInfo struct {
	ProxyID     string `json:"proxy_id"`
	Region      string `json:"region"`
	Address     string `json:"address"`
	Port        int    `json:"port"`
	MaxSessions int    `json:"max_sessions"`
	// Sessions is what the proxy last reported; Assigned is the players of the live
	// allocations bound to it, which is what the pick counts.
	Sessions int  `json:"sessions"`
	Assigned int  `json:"assigned"`
	Relay    bool `json:"relay"`
	// Rooms is the live peer-hosted rooms bound to it; MaxRooms its relay capacity, 0
	// when it has not sent a relay heartbeat within the heartbeat timeout.
	Rooms    int  `json:"rooms"`
	MaxRooms int  `json:"max_rooms"`
	Draining bool `json:"draining"`
	// Healthy is true when the proxy reported within the heartbeat timeout and is not
	// draining: the proxies a new placement in its region can be bound to.
	Healthy    bool      `json:"healthy"`
	ReportedAt time.Time `json:"reported_at"`
}

// proxyLoadQuery reads every registered proxy with its load; $1 is the region (empty for
// all) and $2 the heartbeat timeout in seconds. Ordered least loaded first, by players
// assigned (or reported, when more connected than were assigned) per session of capacity,
// then by id, which is the pick's order.
const proxyLoadQuery = `
	WITH bound AS (
		SELECT a.proxy_id,
		       COALESCE(sum(COALESCE(a.player_count, cardinality(a.player_ids), 0)), 0)::int AS players,
		       count(*) FILTER (WHERE g.transport = 'p2p_host')::int AS rooms
		FROM allocation a
		JOIN game_server g ON g.server_id = a.server_id
		WHERE a.proxy_id IS NOT NULL AND a.status IN ('reserved', 'active')
		GROUP BY a.proxy_id
	)
	SELECT p.proxy_id, p.region, p.public_address, p.public_port, p.max_sessions, p.sessions,
	       COALESCE(b.players, 0), p.relay, COALESCE(b.rooms, 0),
	       COALESCE((SELECT r.max_rooms FROM relay_status r
	                 WHERE r.relay_id = p.proxy_id
	                   AND r.reported_at > now() - make_interval(secs => $2)), 0),
	       p.draining,
	       (NOT p.draining AND p.reported_at > now() - make_interval(secs => $2)),
	       p.reported_at
	FROM gameplay_proxy p
	LEFT JOIN bound b ON b.proxy_id = p.proxy_id
	WHERE $1 = '' OR p.region = $1
	ORDER BY p.region,
	         GREATEST(COALESCE(b.players, 0), p.sessions)::float8 / p.max_sessions,
	         p.proxy_id`

// queryer is what both a pool and a transaction offer.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func (p *Pool) readProxies(ctx context.Context, q queryer, region string) ([]ProxyInfo, error) {
	rows, err := q.Query(ctx, proxyLoadQuery, region, p.timings.HeartbeatTimeout.Seconds())
	if err != nil {
		return nil, fmt.Errorf("read proxies: %w", err)
	}
	defer rows.Close()
	var out []ProxyInfo
	for rows.Next() {
		var pi ProxyInfo
		if err := rows.Scan(&pi.ProxyID, &pi.Region, &pi.Address, &pi.Port, &pi.MaxSessions, &pi.Sessions,
			&pi.Assigned, &pi.Relay, &pi.Rooms, &pi.MaxRooms, &pi.Draining, &pi.Healthy, &pi.ReportedAt); err != nil {
			return nil, fmt.Errorf("read proxies: %w", err)
		}
		out = append(out, pi)
	}
	return out, rows.Err()
}

// Proxies answers every registered proxy of region, or of every region when region is
// empty, least loaded first within a region. It is the "proxies in region R" read the
// region-aware matchmaker and latency probes build on (design/39 §3.6).
func (p *Pool) Proxies(ctx context.Context, region string) ([]ProxyInfo, error) {
	if region != "" && !regionPattern.MatchString(region) {
		return nil, fmt.Errorf("region %q must match %s", region, regionPattern)
	}
	out, err := p.readProxies(ctx, p.db, region)
	if out == nil && err == nil {
		out = []ProxyInfo{}
	}
	return out, err
}

// WithRegion sets the region placements are made in when a request names none: the
// Allocator's ALLOCATOR_REGION. It returns p so main can chain it.
func (p *Pool) WithRegion(region string) *Pool {
	p.region = region
	return p
}

// regionOrDefault is the region a placement is made in.
func (p *Pool) regionOrDefault(region string) string {
	switch {
	case region != "":
		return region
	case p.region != "":
		return p.region
	default:
		return DefaultRegion
	}
}

// pickProxy binds a placement of players in region to a registered proxy, inside the
// reservation's transaction. room asks for a proxy that relays and has room capacity left.
//
// nil, nil means the region has no healthy registered proxy (none registered, all stale):
// the placement is made without the registry, as before it existed. ErrNoCapacity means
// the region has healthy proxies and none can take the placement. A draining proxy is
// healthy for its live placements and never picked.
//
// The pick runs under one advisory lock so two reservations count each other's binding:
// without it both would see the same loads and could overfill the last proxy with room.
// It is taken last in every reservation (after the party or match lock, the server row and
// the room capacity lock), so it cannot close a lock cycle.
func (p *Pool) pickProxy(ctx context.Context, tx pgx.Tx, region string, players int, room bool) (*transport.ProxyRef, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('gameplay_proxy_pick', 0))`); err != nil {
		return nil, fmt.Errorf("lock the proxy pick: %w", err)
	}
	region = p.regionOrDefault(region)
	proxies, err := p.readProxies(ctx, tx, region)
	if err != nil {
		return nil, err
	}
	fleet := false
	for _, c := range proxies {
		if !c.Healthy {
			continue
		}
		fleet = true
		if max(c.Assigned, c.Sessions)+players > c.MaxSessions {
			continue
		}
		if room && (!c.Relay || c.Rooms >= c.MaxRooms) {
			continue
		}
		return &transport.ProxyRef{ID: c.ProxyID, Address: c.Address, Port: c.Port, Region: c.Region}, nil
	}
	if !fleet {
		return nil, nil
	}
	return nil, ErrNoCapacity
}

// proxyColumns are an allocation's bound proxy as the INSERT takes them: all NULL when the
// placement was made without the registry.
func proxyColumns(ref *transport.ProxyRef) (id, address *string, port *int32) {
	if ref == nil {
		return nil, nil, nil
	}
	pt := int32(ref.Port)
	return &ref.ID, &ref.Address, &pt
}

// boundProxy is an allocation's proxy columns as read back.
type boundProxy struct {
	id, address, region string
	port                int32
}

// ref returns the bound proxy, or nil for an allocation made without the registry.
func (b boundProxy) ref() *transport.ProxyRef {
	if b.id == "" {
		return nil
	}
	return &transport.ProxyRef{ID: b.id, Address: b.address, Port: int(b.port), Region: b.region}
}

// boundProxySQL selects an allocation a's bound proxy as four columns (id, address, port,
// region), for a statement that has the allocation as a. The region is the proxy's
// current one, or empty when its row is gone.
const boundProxySQL = `COALESCE(a.proxy_id, ''), COALESCE(a.proxy_address, ''), COALESCE(a.proxy_port, 0),
		       COALESCE((SELECT gp.region FROM gameplay_proxy gp WHERE gp.proxy_id = a.proxy_id), '')`

// ValidRegion reports whether region is shaped like a region name.
func ValidRegion(region string) bool { return regionPattern.MatchString(region) }
