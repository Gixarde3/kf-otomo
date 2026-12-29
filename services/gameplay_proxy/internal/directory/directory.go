// Package directory keeps the proxy's view of which game servers exist.
//
// The Allocator owns the game-server registry and publishes it at
// GET {allocator}/internal/servers with the proxy's service key. The proxy polls it on
// a timer and keeps the last good snapshot: a failed poll is an Allocator blip, and
// routing from a slightly stale table is better than dropping every new session. When a
// ticket names a server the snapshot does not know, the proxy decides on a listing fetched
// after that miss: if none has been fetched since, it fetches one, waiting out the
// once-per-second rate limit when another handshake forced a refresh moments earlier, so a
// server or room that registered moments ago is found without waiting out the poll
// interval. Handshakes that miss at the same time share that one fetch.
//
// The snapshot is read on the UDP hot path, so Lookup must be cheap: it takes an
// RWMutex read lock and a map lookup, nothing more.
package directory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
)

// maxDirectoryBytes bounds the directory response the proxy will read, for the same
// reason the JWKS fetch is bounded: the Allocator is trusted, but a broken deployment
// must not be able to exhaust proxy memory.
const maxDirectoryBytes = 1 << 20

// udpTransport is the one transport this proxy is: otomo-udp (design/22 §3.1). The name
// is duplicated from the Allocator's transport package rather than imported because the
// two services are separate Go modules with no shared library between them; it is a wire
// name, so it is the same string on both sides by contract.
const udpTransport = "otomo-udp"

// RelayTransport is the peer-hosted transport (design 31). Its rows are rooms the proxy
// relays rather than servers it forwards to, and they are served only in relay mode.
const RelayTransport = "p2p_host"

// Server is one entry in the Allocator's directory. InternalAddr is the Docker-network
// address the proxy dials; State is kept for completeness even though routing only
// cares that the server is present, because the Allocator is the authority on whether
// a server should be used. Transport is the module that serves the server, and this
// proxy keeps only the ones it is.
type Server struct {
	ServerID     string `json:"server_id"`
	InternalAddr string `json:"internal_addr"`
	State        string `json:"state"`
	Transport    string `json:"transport"`
	// Room is set on a p2p_host room (docs/p2p-wire-contract.md §7.3): the allocation, the
	// player whose host claim may open the host leg, and the room's client slots.
	Room *RoomInfo `json:"room,omitempty"`
}

// RoomInfo is a room's relay facts from the Allocator.
type RoomInfo struct {
	AllocationID string `json:"allocation_id"`
	HostPlayerID string `json:"host_player_id"`
	MaxSlots     int    `json:"max_slots"`
}

// IsRoom reports whether the entry is a relayed room with its facts present.
func (s Server) IsRoom() bool { return s.Transport == RelayTransport && s.Room != nil }

// serves reports whether this proxy carries a server's transport. An empty name is an
// Allocator old enough not to publish the field, which only ever had otomo-udp to
// publish, so it is served rather than dropped: a mixed-version deployment must not lose
// every match to a rollout order.
func (d *Directory) serves(name string) bool {
	return name == "" || name == udpTransport || (d.cfg.Relay && name == RelayTransport)
}

// Config is everything the Directory needs. Only URL is strictly required; the rest
// exist so tests can inject a clock and a client, and so a missing Logger or Metrics
// falls back to a working default.
type Config struct {
	// URL is the full endpoint, including the /internal/servers path. Key is the
	// base64url service key presented as a bearer token.
	URL string
	Key string

	// Refresh is the poll period. Now is the clock used for the once-per-second guard;
	// nil means time.Now. Wait sleeps for d or until ctx is done, whichever is first, and
	// is how RefreshAfter waits out the rate limit; nil means a real timer. Tests inject
	// Now and Wait together so a wait advances their clock instead of sleeping. Client is
	// the HTTP client; nil means a 5 s-timeout client.
	Refresh time.Duration
	Now     func() time.Time
	Wait    func(ctx context.Context, d time.Duration) error
	Client  *http.Client

	// Relay makes the directory keep p2p_host rooms (PROXY_RELAY_ENABLED). Off, a room is
	// left out like any transport this proxy does not carry.
	Relay bool

	Metrics *metrics.Metrics
	Logger  *slog.Logger
}

// Directory is the polled server table. Build it with New and run it with Run, or call
// Refresh directly to load it synchronously.
type Directory struct {
	cfg    Config
	client *http.Client
	now    func() time.Time
	wait   func(ctx context.Context, d time.Duration) error
	log    *slog.Logger
	m      *metrics.Metrics

	// gate serialises every refresh and guards lastAttempt and lastOK. It is what makes
	// the once-per-second rule exact even when several handshakes miss the same server at
	// the same moment. Because a fetch holds gate from start to finish, whoever holds it
	// knows the attempt that started at lastAttempt has completed, and lastOK is whether
	// it succeeded.
	gate        sync.Mutex
	lastAttempt time.Time
	lastOK      bool

	// mu guards the snapshot the UDP read loop reads.
	mu      sync.RWMutex
	servers map[string]Server
	loaded  bool
	// generation counts successful refreshes, so the relay can tell "missing from a
	// snapshot taken after I created this room" from "not loaded yet".
	generation uint64
}

// New returns an empty Directory. Nothing is fetched until Refresh or Run is called, so
// construction cannot block start-up on an Allocator that is not up yet.
func New(cfg Config) *Directory {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Wait == nil {
		cfg.Wait = sleep
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Directory{
		cfg:     cfg,
		client:  client,
		now:     cfg.Now,
		wait:    cfg.Wait,
		log:     log,
		m:       cfg.Metrics,
		servers: make(map[string]Server),
	}
}

// Run polls until ctx is cancelled, starting with one immediate refresh so readiness
// does not wait a full period. Poll failures are logged and counted and leave the
// previous snapshot in place.
func (d *Directory) Run(ctx context.Context) {
	if err := d.Refresh(ctx); err != nil {
		d.log.Warn("initial server directory refresh failed", slog.Any("error", err))
	}

	ticker := time.NewTicker(d.cfg.Refresh)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := d.Refresh(ctx); err != nil {
				d.log.Warn("server directory refresh failed", slog.Any("error", err))
			}
		}
	}
}

// Refresh fetches the directory and, on success, replaces the snapshot atomically. A
// failure leaves the last good snapshot untouched and returns the error. Every attempt,
// successful or not, advances the rate-limit clock so a broken Allocator cannot be
// hammered by handshakes missing a server.
func (d *Directory) Refresh(ctx context.Context) error {
	d.gate.Lock()
	defer d.gate.Unlock()
	return d.refreshLocked(ctx)
}

// LookupFresh is Lookup for a handshake: on a miss it answers from a listing fetched after
// the miss (RefreshAfter with min as the rate limit), so a server or room the Allocator
// created moments ago is found even when another handshake forced a refresh just before.
// It can wait up to min plus one fetch, so it is for the handshake goroutines, never the
// UDP read loop.
func (d *Directory) LookupFresh(ctx context.Context, id string, min time.Duration) (Server, bool) {
	if s, ok := d.Lookup(id); ok {
		return s, true
	}
	d.RefreshAfter(ctx, d.now(), min)
	return d.Lookup(id)
}

// RefreshAfter makes sure the snapshot comes from a fetch that started after
// missedAt, and reports whether that fetch succeeded. It is the proxy's path when a ticket
// names a server the snapshot does not know:
//
//   - If a fetch that started after missedAt has already completed (another
//     handshake's, or the poll's), it returns at once with that fetch's result.
//   - Otherwise it fetches, but never sooner than min after the last attempt: inside that
//     window it waits (at most min, ending early if ctx is done) and then fetches. A
//     stream of bad tickets still turns into at most one request per min.
//
// Concurrent callers share one fetch: the first to take the gate after the wait fetches,
// and the rest find that fetch completed and return. The wait happens once; after it the
// caller fetches even if the clock has not moved, so a stalled clock cannot loop it.
func (d *Directory) RefreshAfter(ctx context.Context, missedAt time.Time, min time.Duration) bool {
	waited := false
	for {
		d.gate.Lock()
		if d.lastAttempt.After(missedAt) {
			ok := d.lastOK
			d.gate.Unlock()
			return ok
		}
		var wait time.Duration
		if !d.lastAttempt.IsZero() && !waited {
			wait = min - d.now().Sub(d.lastAttempt)
		}
		if wait <= 0 {
			err := d.refreshLocked(ctx)
			d.gate.Unlock()
			return err == nil
		}
		d.gate.Unlock()
		if d.wait(ctx, wait) != nil {
			return false
		}
		waited = true
	}
}

// sleep is the real Wait: d, or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// refreshLocked performs the fetch. The caller holds gate, which is what makes
// lastAttempt and the in-flight request single-threaded.
func (d *Directory) refreshLocked(ctx context.Context) error {
	d.lastAttempt = d.now()
	d.lastOK = false

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.cfg.URL, nil)
	if err != nil {
		d.m.RecordDirectoryRefresh(metrics.RefreshError)
		return fmt.Errorf("build directory request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.Key)

	resp, err := d.client.Do(req)
	if err != nil {
		d.m.RecordDirectoryRefresh(metrics.RefreshError)
		return fmt.Errorf("fetch server directory: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		d.m.RecordDirectoryRefresh(metrics.RefreshError)
		return fmt.Errorf("fetch server directory: unexpected status %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDirectoryBytes))
	if err != nil {
		d.m.RecordDirectoryRefresh(metrics.RefreshError)
		return fmt.Errorf("read server directory: %w", err)
	}

	var body struct {
		Servers []Server `json:"servers"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		d.m.RecordDirectoryRefresh(metrics.RefreshError)
		return fmt.Errorf("decode server directory: %w", err)
	}

	table := make(map[string]Server, len(body.Servers))
	unserved := 0
	for _, s := range body.Servers {
		if s.ServerID == "" {
			// A nameless entry can never be looked up and would only hide a broken
			// Allocator response, so it is a decode error rather than a silent skip.
			d.m.RecordDirectoryRefresh(metrics.RefreshError)
			return fmt.Errorf("server directory entry has no server_id")
		}
		// A server of another transport is not this proxy's to carry: its players never
		// dial here, and its internal_addr means nothing to forwarding. Leaving it out
		// of the table is what makes a ticket for it answer "unknown server" instead of
		// opening a session that forwards into nothing. It is not an error and it does
		// not affect readiness: a healthy proxy next to a room server is the expected
		// deployment, not a fault.
		if !d.serves(s.Transport) {
			unserved++
			continue
		}
		table[s.ServerID] = s
	}
	if unserved > 0 {
		d.log.Debug("left out servers of transports this proxy does not carry",
			slog.Int("count", unserved), slog.String("transport", udpTransport))
	}

	d.mu.Lock()
	d.servers = table
	d.loaded = true
	d.generation++
	d.mu.Unlock()

	d.lastOK = true
	d.m.RecordDirectoryRefresh(metrics.RefreshOK)
	d.m.SetDirectoryServers(len(table))
	return nil
}

// Lookup returns the server named by id from the last good snapshot. The read lock is
// the only synchronisation on the UDP hot path.
func (d *Directory) Lookup(id string) (Server, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	s, ok := d.servers[id]
	return s, ok
}

// Loaded reports whether a snapshot has ever been installed. A later failed refresh
// does not clear it, which is what keeps /readyz from flapping during an Allocator
// restart.
func (d *Directory) Loaded() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.loaded
}

// Len returns the size of the current snapshot. It exists for tests and log lines, not
// for routing.
func (d *Directory) Len() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.servers)
}

// Generation returns how many refreshes have succeeded. A room absent from a snapshot whose
// generation is later than the one the room was created under is one the Allocator ended.
func (d *Directory) Generation() uint64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.generation
}
