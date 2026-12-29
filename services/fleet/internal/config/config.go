// Package config reads and validates the fleet service's configuration from the environment.
//
// Load runs once per command and reports every problem at once rather than stopping at the first, so
// one start-up tells an operator everything wrong with a container's environment.
//
// The fleet service has two sides in one binary: serve is the control plane's (the CA, the staff API
// and the regional link listener), agent is a region's (enrol, heartbeat, renew). Each reads only its
// own variables: FLEET_* for serve, FLEET_AGENT_* for the agent.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
)

// Mode names the command a configuration is loaded for.
type Mode string

const (
	ModeServe   Mode = "serve"
	ModeMigrate Mode = "migrate"
)

// Config is the control plane side's configuration.
type Config struct {
	ListenAddr  string // FLEET_LISTEN_ADDR: the staff API, proxied by gateway_dev
	MetricsAddr string // FLEET_METRICS_ADDR: health, readiness, metrics and pprof
	LinkAddr    string // FLEET_LINK_ADDR: the regional link (mutual TLS)

	DatabaseURL string // FLEET_DATABASE_URL
	DBMaxConns  int32  // FLEET_DB_MAX_CONNS

	Jurisdiction      string // FLEET_JURISDICTION
	JurisdictionLabel string // FLEET_JURISDICTION_LABEL
	// LocalRegion is the region the control plane's own stack serves (ALLOCATOR_REGION), shown in the
	// fleet view beside the enrolled ones.
	LocalRegion string // FLEET_LOCAL_REGION

	LinkHosts     []string // FLEET_LINK_HOSTS: the names and addresses regions dial
	LinkPublicURL string   // FLEET_LINK_PUBLIC_URL: put in every token; default https://<first host>:<link port>

	CACertFile        string // FLEET_CA_CERT_FILE
	CAKeyFile         string // FLEET_CA_KEY_FILE
	CAExtraBundleFile string // FLEET_CA_EXTRA_BUNDLE_FILE: a previous CA, during a rotation

	CertLifetime time.Duration // FLEET_CERT_LIFETIME
	TokenTTL     time.Duration // FLEET_TOKEN_TTL: the default for a minted token
	TokenMaxTTL  time.Duration // FLEET_TOKEN_MAX_TTL

	PlayerJWKSFile string // FLEET_PLAYER_JWKS_FILE: served to regional gateways

	StaffJWKSURL  string // FLEET_STAFF_JWKS_URL
	StaffJWKSFile string // FLEET_STAFF_JWKS_FILE
	StaffIssuer   string
	StaffAudience string
	JWKSRefresh   time.Duration
	JWTClockSkew  time.Duration

	// HeartbeatStale and HeartbeatOffline are the ages after which the fleet view calls a node stale
	// and offline.
	HeartbeatStale   time.Duration // FLEET_HEARTBEAT_STALE
	HeartbeatOffline time.Duration // FLEET_HEARTBEAT_OFFLINE

	// MatchmakerURL and SessionURL are the internal listeners a region's Allocator calls
	// back through the relay (design/43 §6). Empty: that callback is refused.
	MatchmakerURL string // FLEET_MATCHMAKER_URL
	SessionURL    string // FLEET_SESSION_URL

	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        slog.Level
}

// Load builds the Config for mode.
func Load(mode Mode) (Config, error) {
	var problems []string
	e := env{problems: &problems}
	cfg := Config{
		ListenAddr:        e.str("FLEET_LISTEN_ADDR", ":8080"),
		MetricsAddr:       e.str("FLEET_METRICS_ADDR", ":9090"),
		LinkAddr:          e.str("FLEET_LINK_ADDR", ":7443"),
		DatabaseURL:       e.str("FLEET_DATABASE_URL", ""),
		DBMaxConns:        int32(e.integer("FLEET_DB_MAX_CONNS", 4, 1, 50)),
		Jurisdiction:      e.str("FLEET_JURISDICTION", "default"),
		JurisdictionLabel: e.str("FLEET_JURISDICTION_LABEL", ""),
		LocalRegion:       e.str("FLEET_LOCAL_REGION", "default"),
		LinkPublicURL:     e.str("FLEET_LINK_PUBLIC_URL", ""),
		CACertFile:        e.str("FLEET_CA_CERT_FILE", "/run/secrets/fleet/ca.crt"),
		CAKeyFile:         e.str("FLEET_CA_KEY_FILE", "/run/secrets/fleet/ca.key"),
		CAExtraBundleFile: e.str("FLEET_CA_EXTRA_BUNDLE_FILE", ""),
		CertLifetime:      e.dur("FLEET_CERT_LIFETIME", pki.DefaultClientLifetime),
		TokenTTL:          e.dur("FLEET_TOKEN_TTL", 24*time.Hour),
		TokenMaxTTL:       e.dur("FLEET_TOKEN_MAX_TTL", 7*24*time.Hour),
		PlayerJWKSFile:    e.str("FLEET_PLAYER_JWKS_FILE", ""),
		StaffJWKSURL:      e.str("FLEET_STAFF_JWKS_URL", ""),
		StaffJWKSFile:     e.str("FLEET_STAFF_JWKS_FILE", ""),
		StaffIssuer:       e.str("FLEET_STAFF_ISSUER", "https://admin-auth.otomo.internal"),
		StaffAudience:     e.str("FLEET_STAFF_AUDIENCE", "otomo:staff"),
		JWKSRefresh:       e.dur("FLEET_JWKS_REFRESH", 5*time.Minute),
		JWTClockSkew:      e.skew("FLEET_JWT_CLOCK_SKEW", 30*time.Second),
		HeartbeatStale:    e.dur("FLEET_HEARTBEAT_STALE", 45*time.Second),
		HeartbeatOffline:  e.dur("FLEET_HEARTBEAT_OFFLINE", 5*time.Minute),
		MatchmakerURL:     strings.TrimRight(e.str("FLEET_MATCHMAKER_URL", ""), "/"),
		SessionURL:        strings.TrimRight(e.str("FLEET_SESSION_URL", ""), "/"),
		ReadTimeout:       e.dur("FLEET_READ_TIMEOUT", 10*time.Second),
		WriteTimeout:      e.dur("FLEET_WRITE_TIMEOUT", 15*time.Second),
		IdleTimeout:       e.dur("FLEET_IDLE_TIMEOUT", 5*time.Minute),
		ShutdownTimeout:   e.dur("FLEET_SHUTDOWN_TIMEOUT", 10*time.Second),
		LogLevel:          e.level("FLEET_LOG_LEVEL", slog.LevelInfo),
	}
	for _, h := range strings.Split(os.Getenv("FLEET_LINK_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			cfg.LinkHosts = append(cfg.LinkHosts, h)
		}
	}
	if cfg.DatabaseURL == "" {
		problems = append(problems, "FLEET_DATABASE_URL is required")
	}
	if mode == ModeServe {
		for _, u := range []struct{ key, value string }{{"FLEET_MATCHMAKER_URL", cfg.MatchmakerURL}, {"FLEET_SESSION_URL", cfg.SessionURL}} {
			if u.value == "" {
				continue
			}
			if pu, err := url.Parse(u.value); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
				problems = append(problems, fmt.Sprintf("%s %q is not http(s)://host:port", u.key, u.value))
			}
		}
		if !pki.ValidID(cfg.Jurisdiction) {
			problems = append(problems, fmt.Sprintf("FLEET_JURISDICTION %q is not 1-32 lowercase letters, digits and dashes", cfg.Jurisdiction))
		}
		if !pki.ValidID(cfg.LocalRegion) {
			problems = append(problems, fmt.Sprintf("FLEET_LOCAL_REGION %q is not 1-32 lowercase letters, digits and dashes", cfg.LocalRegion))
		}
		if len(cfg.LinkHosts) == 0 {
			problems = append(problems, "FLEET_LINK_HOSTS is required: the host name (or address) regions reach this control plane's link at")
		}
		if cfg.StaffJWKSURL == "" && cfg.StaffJWKSFile == "" {
			problems = append(problems, "FLEET_STAFF_JWKS_URL (or FLEET_STAFF_JWKS_FILE) is required")
		}
		if cfg.CertLifetime < pki.MinClientLifetime || cfg.CertLifetime > pki.MaxClientLifetime {
			problems = append(problems, fmt.Sprintf("FLEET_CERT_LIFETIME %s must be from %s to %s", cfg.CertLifetime, pki.MinClientLifetime, pki.MaxClientLifetime))
		}
		if cfg.TokenTTL < MinTokenTTL || cfg.TokenTTL > cfg.TokenMaxTTL {
			problems = append(problems, fmt.Sprintf("FLEET_TOKEN_TTL %s must be from %s to FLEET_TOKEN_MAX_TTL (%s)", cfg.TokenTTL, MinTokenTTL, cfg.TokenMaxTTL))
		}
		if cfg.HeartbeatOffline <= cfg.HeartbeatStale {
			problems = append(problems, "FLEET_HEARTBEAT_OFFLINE must be longer than FLEET_HEARTBEAT_STALE")
		}
		if cfg.LinkPublicURL == "" && len(cfg.LinkHosts) > 0 {
			cfg.LinkPublicURL = "https://" + hostPort(cfg.LinkHosts[0], portOf(cfg.LinkAddr))
		}
		if cfg.LinkPublicURL != "" {
			if u, err := url.Parse(cfg.LinkPublicURL); err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") {
				problems = append(problems, fmt.Sprintf("FLEET_LINK_PUBLIC_URL %q is not https://host:port", cfg.LinkPublicURL))
			}
			cfg.LinkPublicURL = strings.TrimRight(cfg.LinkPublicURL, "/")
		}
	}
	if len(problems) > 0 {
		return cfg, errors.New("fleet: invalid configuration:\n  " + strings.Join(problems, "\n  "))
	}
	return cfg, nil
}

// MinTokenTTL is the shortest lifetime a minted token may have.
const MinTokenTTL = 5 * time.Minute

// Agent is the region side's configuration.
type Agent struct {
	ControlURL        string        // FLEET_AGENT_CONTROL_URL; "" takes the token's
	Token             string        // FLEET_AGENT_TOKEN, or the contents of FLEET_AGENT_TOKEN_FILE
	TokenFile         string        // FLEET_AGENT_TOKEN_FILE
	Node              string        // FLEET_AGENT_NODE
	Region            string        // FLEET_AGENT_REGION: refuse a token or an enrolment for another region
	StateDir          string        // FLEET_AGENT_STATE_DIR
	Probes            string        // FLEET_AGENT_PROBES: name=http://host:port,...
	HeartbeatInterval time.Duration // FLEET_AGENT_HEARTBEAT_INTERVAL
	JWKSFile          string        // FLEET_AGENT_JWKS_FILE: where the player key set is written
	JWKSInterval      time.Duration // FLEET_AGENT_JWKS_INTERVAL
	MetricsAddr       string        // FLEET_AGENT_METRICS_ADDR
	// AllocatorURL is the region's Allocator's internal listener (FLEET_AGENT_ALLOCATOR_URL).
	// Set, the agent relays the control plane's calls to it and reports its proxies
	// (design/43 §6); empty, the agent only heartbeats, as before.
	AllocatorURL string
	// AllocatorKeyFile is the matchmaker key the agent reads the Allocator's proxy list with
	// (FLEET_AGENT_ALLOCATOR_KEY_FILE): the same allocator_matchmaker.key the region's
	// Allocator already holds. Empty: no proxies are reported.
	AllocatorKeyFile string
	// CallbackAddr is where the agent takes the Allocator's callbacks to relay them to the
	// control plane (FLEET_AGENT_CALLBACK_ADDR): the Allocator's ALLOCATOR_MATCHMAKER_URL and
	// ALLOCATOR_SESSION_URL point at http://<agent><addr>/relay/matchmaker and /relay/session.
	CallbackAddr string
	LogLevel     slog.Level
}

// LoadAgent builds the agent's configuration.
func LoadAgent() (Agent, error) {
	var problems []string
	e := env{problems: &problems}
	cfg := Agent{
		ControlURL:        strings.TrimRight(e.str("FLEET_AGENT_CONTROL_URL", ""), "/"),
		Token:             e.str("FLEET_AGENT_TOKEN", ""),
		TokenFile:         e.str("FLEET_AGENT_TOKEN_FILE", ""),
		Node:              e.str("FLEET_AGENT_NODE", "node-1"),
		Region:            e.str("FLEET_AGENT_REGION", ""),
		StateDir:          e.str("FLEET_AGENT_STATE_DIR", "/var/lib/otomo/fleet-agent"),
		Probes:            e.str("FLEET_AGENT_PROBES", ""),
		HeartbeatInterval: e.dur("FLEET_AGENT_HEARTBEAT_INTERVAL", 15*time.Second),
		JWKSFile:          e.str("FLEET_AGENT_JWKS_FILE", ""),
		JWKSInterval:      e.dur("FLEET_AGENT_JWKS_INTERVAL", 5*time.Minute),
		MetricsAddr:       e.str("FLEET_AGENT_METRICS_ADDR", ":9090"),
		AllocatorURL:      strings.TrimRight(e.str("FLEET_AGENT_ALLOCATOR_URL", ""), "/"),
		AllocatorKeyFile:  e.str("FLEET_AGENT_ALLOCATOR_KEY_FILE", ""),
		CallbackAddr:      e.str("FLEET_AGENT_CALLBACK_ADDR", ""),
		LogLevel:          e.level("FLEET_LOG_LEVEL", slog.LevelInfo),
	}
	if cfg.AllocatorURL != "" {
		if u, err := url.Parse(cfg.AllocatorURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			problems = append(problems, fmt.Sprintf("FLEET_AGENT_ALLOCATOR_URL %q is not http(s)://host:port", cfg.AllocatorURL))
		}
	}
	if !pki.ValidID(cfg.Node) {
		problems = append(problems, fmt.Sprintf("FLEET_AGENT_NODE %q is not 1-32 lowercase letters, digits and dashes", cfg.Node))
	}
	if cfg.Region != "" && !pki.ValidID(cfg.Region) {
		problems = append(problems, fmt.Sprintf("FLEET_AGENT_REGION %q is not 1-32 lowercase letters, digits and dashes", cfg.Region))
	}
	if cfg.ControlURL != "" {
		if u, err := url.Parse(cfg.ControlURL); err != nil || u.Scheme != "https" || u.Host == "" {
			problems = append(problems, fmt.Sprintf("FLEET_AGENT_CONTROL_URL %q is not https://host:port", cfg.ControlURL))
		}
	}
	if cfg.Token != "" && cfg.TokenFile != "" {
		problems = append(problems, "set FLEET_AGENT_TOKEN or FLEET_AGENT_TOKEN_FILE, not both")
	}
	if len(problems) > 0 {
		return cfg, errors.New("fleet agent: invalid configuration:\n  " + strings.Join(problems, "\n  "))
	}
	return cfg, nil
}

func portOf(addr string) string {
	if i := strings.LastIndexByte(addr, ':'); i >= 0 && i < len(addr)-1 {
		return addr[i+1:]
	}
	return "7443"
}

func hostPort(host, port string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return host + ":" + port
}

// env reads variables and records what is wrong with them.
type env struct{ problems *[]string }

func (e env) str(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func (e env) integer(key string, def, lo, hi int) int {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		*e.problems = append(*e.problems, fmt.Sprintf("%s %q must be an integer from %d to %d", key, raw, lo, hi))
		return def
	}
	return n
}

func (e env) dur(key string, def time.Duration) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		*e.problems = append(*e.problems, fmt.Sprintf("%s %q is not a positive duration", key, raw))
		return def
	}
	return d
}

func (e env) skew(key string, def time.Duration) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		*e.problems = append(*e.problems, fmt.Sprintf("%s %q is not a non-negative duration", key, raw))
		return def
	}
	return d
}

func (e env) level(key string, def slog.Level) slog.Level {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(raw)); err != nil {
		*e.problems = append(*e.problems, fmt.Sprintf("%s %q is not a log level (debug, info, warn, error)", key, raw))
		return def
	}
	return l
}
