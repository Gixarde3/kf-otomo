// Package config reads and validates the Gameplay Proxy's configuration from the
// environment.
//
// Load runs once at start-up and reports every problem at once rather than stopping at
// the first, so a single start-up tells an operator everything wrong with a container's
// environment. Durations are Go duration strings ("30s", "15m") and the log level is a
// slog name (debug, info, warn, error).
//
// Nothing here reads a file. The Allocator key is a path, and whether it is readable
// and well formed is checked in main; that keeps Load a pure function of the
// environment and lets every configuration test run without a secrets mount.
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config is the fully resolved configuration. Every field is filled in by Load, from
// its environment variable or from that variable's default; no field is left for a
// caller to supply.
type Config struct {
	// ListenAddr is the public UDP listener players send handshakes and game traffic
	// to. MetricsAddr is the private HTTP listener for health and Prometheus; like the
	// Allocator's it has no authentication of its own, so it must never be exposed
	// outside the Docker network.
	ListenAddr  string // PROXY_LISTEN_ADDR
	MetricsAddr string // PROXY_METRICS_ADDR

	// AllocatorURL is the Allocator's Compose address. The proxy fetches both the
	// ticket JWKS and the server directory from it, over the internal network only.
	AllocatorURL string // PROXY_ALLOCATOR_URL

	// AllocatorKeyPath points at the base64url key the proxy presents as a bearer
	// token when it polls /internal/servers. It is a path, not the key, so the secret
	// never enters the process environment.
	AllocatorKeyPath string // PROXY_ALLOCATOR_KEY_PATH

	// Issuer and Audience are the iss and aud the proxy requires on a ticket. They
	// have the same defaults as the Allocator's signing configuration, so an
	// unconfigured pair still matches in a normal deployment.
	Issuer   string // PROXY_TICKET_ISSUER
	Audience string // PROXY_TICKET_AUDIENCE

	// IdleTimeout is how long a client-to-server session may go without a datagram in
	// either direction before the proxy forgets it. DirectoryRefresh is how often the
	// proxy polls the Allocator for the server table.
	IdleTimeout      time.Duration // PROXY_IDLE_TIMEOUT
	DirectoryRefresh time.Duration // PROXY_DIRECTORY_REFRESH

	// MaxSessions bounds the number of live client sessions. A handshake that would
	// exceed it is refused rather than allowed to grow memory without limit.
	MaxSessions int // PROXY_MAX_SESSIONS

	// ShutdownTimeout bounds the private HTTP listener's graceful drain on SIGTERM.
	ShutdownTimeout time.Duration // PROXY_SHUTDOWN_TIMEOUT

	LogLevel slog.Level // PROXY_LOG_LEVEL

	// Relay is relay mode for peer-hosted matches (design 31, docs/p2p-wire-contract.md).
	// Off by default; every other relay field is read either way so a typo is reported
	// before the flag is turned on.
	Relay Relay

	// Fleet is this proxy's place in the proxy registry (design/39 §3). With no ProxyID
	// the proxy does not register and behaves exactly as a single proxy always has.
	Fleet Fleet

	// LatencyProbePerIP and LatencyProbeTotal are the OTL1 latency-probe answers per
	// second, per source IP and in all (design/43 §2), each with a one-second burst.
	LatencyProbePerIP int // PROXY_LATENCY_PROBE_PER_IP
	LatencyProbeTotal int // PROXY_LATENCY_PROBE_TOTAL
}

// Fleet is the proxy-registry configuration.
type Fleet struct {
	// ProxyID is this proxy's id in the Allocator's registry and in the prx claim of every
	// ticket bound to it. Empty: do not register, accept unbound tickets only.
	ProxyID string // PROXY_ID
	// PublicAddress and PublicPort are what players dial to reach this proxy, reported to
	// the Allocator and put in the descriptors of the placements bound to it. The port
	// defaults to the port of PROXY_LISTEN_ADDR.
	PublicAddress string // PROXY_PUBLIC_ADDRESS
	PublicPort    int    // PROXY_PUBLIC_PORT
	// Region is PROXY_REGION, or "default" (the Allocator's default region) when unset.
	Region string
	// AcceptUnbound lets a proxy with an id accept a ticket that names no proxy. Deprecated:
	// in a fleet an unbound ticket is valid at every proxy that accepts them, so a copy can
	// be used once per proxy. Turn it off once every Allocator binds its placements.
	AcceptUnbound bool // PROXY_ACCEPT_UNBOUND_TICKETS
	// RegisterInterval is the registry heartbeat period; it must be well inside the
	// Allocator's ALLOCATOR_HEARTBEAT_TIMEOUT (15 s by default).
	RegisterInterval time.Duration // PROXY_REGISTER_INTERVAL
}

// Relay is the relay-mode configuration. Budgets are per second with a burst of twice the
// rate; host budgets are per client slot.
type Relay struct {
	Enabled        bool          // PROXY_RELAY_ENABLED
	RelayID        string        // PROXY_RELAY_ID: this relay's name in the Allocator's relay_status
	Region         string        // PROXY_REGION: refuse claims from another region, rooms' and dedicated servers'; empty skips the check
	MaxRooms       int           // PROXY_MAX_ROOMS
	ClientPPS      int           // PROXY_RELAY_CLIENT_PPS
	ClientBPS      int           // PROXY_RELAY_CLIENT_BPS
	HostPPSPerSlot int           // PROXY_RELAY_HOST_PPS_PER_SLOT
	HostBPSPerSlot int           // PROXY_RELAY_HOST_BPS_PER_SLOT
	RoomPPS        int           // PROXY_RELAY_ROOM_PPS
	RoomBPS        int           // PROXY_RELAY_ROOM_BPS
	MaxDatagram    int           // PROXY_RELAY_MAX_DATAGRAM (host leg, header included)
	HostIdle       time.Duration // PROXY_RELAY_HOST_IDLE
	Grace          time.Duration // PROXY_RELAY_GRACE
	AttachTimeout  time.Duration // PROXY_RELAY_ATTACH_TIMEOUT: forget a room nobody hosted
	Heartbeat      time.Duration // PROXY_RELAY_HEARTBEAT: the Allocator report period
	ProbePerIP     int           // PROXY_PROBE_PER_IP: OTP1 answers per second per source IP
	ProbeTotal     int           // PROXY_PROBE_TOTAL: OTP1 answers per second in all
}

// Load builds the Config, reading each variable through the helpers below.
//
// A malformed or out-of-range value is not fatal on its own: its default is used and
// the problem recorded, so the returned error names every variable that needs fixing at
// once instead of one per restart.
func Load() (Config, error) {
	var problems []string

	cfg := Config{
		ListenAddr:       stringVar("PROXY_LISTEN_ADDR", ":27000"),
		MetricsAddr:      stringVar("PROXY_METRICS_ADDR", ":9090"),
		AllocatorURL:     stringVar("PROXY_ALLOCATOR_URL", "http://allocator:8080"),
		AllocatorKeyPath: stringVar("PROXY_ALLOCATOR_KEY_PATH", "/run/secrets/allocator_proxy.key"),
		Issuer:           stringVar("PROXY_TICKET_ISSUER", "https://allocator.otomo.internal"),
		Audience:         stringVar("PROXY_TICKET_AUDIENCE", "otomo:gameserver"),
		IdleTimeout:      durVar("PROXY_IDLE_TIMEOUT", 30*time.Second, &problems),
		DirectoryRefresh: durVar("PROXY_DIRECTORY_REFRESH", 5*time.Second, &problems),
		MaxSessions:      intVar("PROXY_MAX_SESSIONS", 2000, 1, 1_000_000, &problems),
		ShutdownTimeout:  durVar("PROXY_SHUTDOWN_TIMEOUT", 15*time.Second, &problems),
		LogLevel:         levelVar("PROXY_LOG_LEVEL", slog.LevelInfo, &problems),
		Relay: Relay{
			Enabled:        boolVar("PROXY_RELAY_ENABLED", false, &problems),
			RelayID:        stringVar("PROXY_RELAY_ID", "default"),
			Region:         os.Getenv("PROXY_REGION"),
			MaxRooms:       intVar("PROXY_MAX_ROOMS", 25, 1, 10_000, &problems),
			ClientPPS:      intVar("PROXY_RELAY_CLIENT_PPS", 120, 1, 100_000, &problems),
			ClientBPS:      intVar("PROXY_RELAY_CLIENT_BPS", 48<<10, 1500, 100<<20, &problems),
			HostPPSPerSlot: intVar("PROXY_RELAY_HOST_PPS_PER_SLOT", 120, 1, 100_000, &problems),
			HostBPSPerSlot: intVar("PROXY_RELAY_HOST_BPS_PER_SLOT", 64<<10, 1500, 100<<20, &problems),
			RoomPPS:        intVar("PROXY_RELAY_ROOM_PPS", 1000, 1, 1_000_000, &problems),
			RoomBPS:        intVar("PROXY_RELAY_ROOM_BPS", 512<<10, 1500, 1<<30, &problems),
			MaxDatagram:    intVar("PROXY_RELAY_MAX_DATAGRAM", 1410, 64, 65507, &problems),
			HostIdle:       durVar("PROXY_RELAY_HOST_IDLE", 10*time.Second, &problems),
			Grace:          durVar("PROXY_RELAY_GRACE", 30*time.Second, &problems),
			AttachTimeout:  durVar("PROXY_RELAY_ATTACH_TIMEOUT", 90*time.Second, &problems),
			Heartbeat:      durVar("PROXY_RELAY_HEARTBEAT", 5*time.Second, &problems),
			ProbePerIP:     intVar("PROXY_PROBE_PER_IP", 20, 1, 10_000, &problems),
			ProbeTotal:     intVar("PROXY_PROBE_TOTAL", 2000, 1, 1_000_000, &problems),
		},
		Fleet: Fleet{
			ProxyID:          os.Getenv("PROXY_ID"),
			PublicAddress:    os.Getenv("PROXY_PUBLIC_ADDRESS"),
			Region:           stringVar("PROXY_REGION", "default"),
			AcceptUnbound:    boolVar("PROXY_ACCEPT_UNBOUND_TICKETS", true, &problems),
			RegisterInterval: durVar("PROXY_REGISTER_INTERVAL", 5*time.Second, &problems),
		},
	}
	cfg.LatencyProbePerIP = intVar("PROXY_LATENCY_PROBE_PER_IP", 10, 1, 10_000, &problems)
	cfg.LatencyProbeTotal = intVar("PROXY_LATENCY_PROBE_TOTAL", 2000, 1, 1_000_000, &problems)
	problems = append(problems, cfg.Fleet.resolve(cfg.ListenAddr, &cfg.Relay)...)

	// The Allocator URL is the proxy's only upstream: every ticket key and every
	// server address comes from it. A typo in the scheme or host is indistinguishable
	// from the Allocator being down once the process is running, so it is checked for
	// shape here.
	if u, err := url.Parse(cfg.AllocatorURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		problems = append(problems, fmt.Sprintf("PROXY_ALLOCATOR_URL %q is not an absolute http(s) URL", cfg.AllocatorURL))
	}

	// The defaults above keep these non-empty; the checks state the requirement
	// explicitly so a future default of "" cannot quietly turn a missing value into a
	// listener that binds everywhere or a request with no Authorization header.
	for _, c := range []struct {
		key, value string
	}{
		{"PROXY_LISTEN_ADDR", cfg.ListenAddr},
		{"PROXY_METRICS_ADDR", cfg.MetricsAddr},
		{"PROXY_ALLOCATOR_KEY_PATH", cfg.AllocatorKeyPath},
		{"PROXY_TICKET_ISSUER", cfg.Issuer},
		{"PROXY_TICKET_AUDIENCE", cfg.Audience},
	} {
		if c.value == "" {
			problems = append(problems, fmt.Sprintf("%s is required", c.key))
		}
	}

	if cfg.Relay.Enabled && !relayIDPattern.MatchString(cfg.Relay.RelayID) {
		problems = append(problems, fmt.Sprintf("PROXY_RELAY_ID %q must be 1-63 lowercase letters, digits, dots, dashes or underscores", cfg.Relay.RelayID))
	}

	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// stringVar returns the value of key, or def when it is unset or empty. Treating an
// empty value as unset means an environment variable set to "" cannot silently blank
// out a default.
func stringVar(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// intVar parses key as an integer within [min, max], recording a problem and returning
// def when it is not. The bounds are checked here rather than left to the caller
// because a session limit outside its range is a configuration error, not a value to
// clamp.
func intVar(key string, def, min, max int, problems *[]string) int {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not an integer", key, raw))
		return def
	}
	if n < min || n > max {
		*problems = append(*problems, fmt.Sprintf("%s %q must be between %d and %d", key, raw, min, max))
		return def
	}
	return n
}

// durVar parses key as a positive Go duration ("30s", "15m"), recording a problem and
// returning def when it is not. A zero or negative timeout is rejected rather than
// passed to the idle reaper, where it would mean "expire immediately" rather than "no
// timeout".
func durVar(key string, def time.Duration, problems *[]string) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a duration", key, raw))
		return def
	}
	if d <= 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q must be positive", key, raw))
		return def
	}
	return d
}

// levelVar parses key as a slog level name, recording a problem and returning def when
// it is not. Go's own UnmarshalText defines the accepted spellings, so this accepts
// exactly what slog accepts and nothing extra.
func levelVar(key string, def slog.Level, problems *[]string) slog.Level {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(raw)); err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a log level (debug, info, warn, error)", key, raw))
		return def
	}
	return lvl
}

// relayIDPattern is the Allocator's relay_status.relay_id CHECK, and its
// gameplay_proxy.proxy_id CHECK.
var relayIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// regionPattern is the Allocator's region rule.
var regionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// resolve fills the public port and the relay id from the proxy id and returns every
// problem with the fleet settings.
//
// A registered proxy is one relay: its relay id is its proxy id, because the Allocator
// binds a room to a proxy and counts that proxy's relay capacity under the same id. A
// PROXY_RELAY_ID that says otherwise is refused rather than silently ignored.
func (f *Fleet) resolve(listenAddr string, relay *Relay) []string {
	var problems []string
	if raw := os.Getenv("PROXY_PUBLIC_PORT"); raw != "" {
		f.PublicPort = intVar("PROXY_PUBLIC_PORT", 0, 1, 65535, &problems)
	} else if i := strings.LastIndex(listenAddr, ":"); i >= 0 {
		if n, err := strconv.Atoi(listenAddr[i+1:]); err == nil && n > 0 && n <= 65535 {
			f.PublicPort = n
		}
	}
	if f.ProxyID == "" {
		if !f.AcceptUnbound {
			problems = append(problems, "PROXY_ACCEPT_UNBOUND_TICKETS=false needs PROXY_ID: a proxy without an id accepts only unbound tickets")
		}
		return problems
	}
	if !relayIDPattern.MatchString(f.ProxyID) {
		problems = append(problems, fmt.Sprintf("PROXY_ID %q must be 1-63 lowercase letters, digits, dots, dashes or underscores", f.ProxyID))
	}
	if f.PublicAddress == "" {
		problems = append(problems, "PROXY_PUBLIC_ADDRESS is required with PROXY_ID: it is the address players are sent to")
	}
	if f.PublicPort == 0 {
		problems = append(problems, "PROXY_PUBLIC_PORT is required with PROXY_ID when PROXY_LISTEN_ADDR names no port")
	}
	if !regionPattern.MatchString(f.Region) {
		problems = append(problems, fmt.Sprintf("PROXY_REGION %q must be lowercase letters, digits and dashes, 1-63 of them", f.Region))
	}
	if explicit := os.Getenv("PROXY_RELAY_ID"); explicit != "" && explicit != f.ProxyID {
		problems = append(problems, fmt.Sprintf("PROXY_RELAY_ID %q differs from PROXY_ID %q: a registered proxy relays under its own id", explicit, f.ProxyID))
	}
	relay.RelayID = f.ProxyID
	return problems
}

// boolVar parses key as a boolean, recording a problem and returning def when it is not one.
func boolVar(key string, def bool, problems *[]string) bool {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a boolean (true or false)", key, raw))
		return def
	}
	return b
}
