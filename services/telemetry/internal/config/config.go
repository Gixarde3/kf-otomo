// Package config reads and validates the telemetry service's configuration from the environment.
//
// Load runs once per command and reports every problem at once rather than stopping at the first, so one
// start-up tells an operator everything wrong with a container's environment. Durations are Go duration
// strings ("30s", "24h"), sizes are plain integers in the unit the name says, and the log level is a slog
// name.
//
// Every limit that protects the service from a hostile client has a default here and a variable, so an
// operator can tighten it without a rebuild; none can be set to a value that disables it (zero and
// negative values are refused), because "unlimited" is not a setting for a public upload route.
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Mode names the command a configuration is loaded for: only serve needs the identity domains, Valkey
// and the listeners; migrate needs the database and nothing else.
type Mode string

const (
	ModeServe   Mode = "serve"
	ModeMigrate Mode = "migrate"
)

// Config is the fully resolved configuration for one command.
type Config struct {
	ListenAddr  string // TELEMETRY_LISTEN_ADDR: player and staff routes, forwarded by the gateways
	MetricsAddr string // TELEMETRY_METRICS_ADDR: health, readiness, metrics and pprof
	// InternalAddr is TELEMETRY_INTERNAL_ADDR: the optional internal listener, which carries the
	// subject routes (export and erase one player, design/41) behind PrivacyKeyPath. Empty, the
	// default, runs none.
	InternalAddr string
	// PrivacyKeyPath is TELEMETRY_PRIVACY_KEY_PATH: telemetry_session.key, the key Session's privacy
	// orchestrator presents there.
	PrivacyKeyPath string

	DatabaseURL string // TELEMETRY_DATABASE_URL
	DBMaxConns  int32  // TELEMETRY_DB_MAX_CONNS
	ValkeyURL   string // TELEMETRY_VALKEY_URL: the rate limit and quota counters

	PlayerJWKSURL  string // TELEMETRY_PLAYER_JWKS_URL, local development only
	PlayerJWKSFile string // TELEMETRY_PLAYER_JWKS_FILE: the JWKS Auth exports
	PlayerIssuer   string
	PlayerAudience string
	StaffJWKSURL   string // TELEMETRY_STAFF_JWKS_URL
	StaffJWKSFile  string // TELEMETRY_STAFF_JWKS_FILE
	StaffIssuer    string
	StaffAudience  string
	JWKSRefresh    time.Duration
	JWTClockSkew   time.Duration

	// HMACKeyFile holds the key the player id is HMACed with: at least 32 bytes, read at start-up.
	HMACKeyFile string // TELEMETRY_HMAC_KEY_FILE
	// EventSchemaFile is the operator's allow-list of gameplay events. Empty: none are allowed.
	EventSchemaFile string // TELEMETRY_EVENT_SCHEMA_FILE

	// LogRoot is the service's own volume: crash logs live under it and nothing else is written.
	LogRoot     string // TELEMETRY_LOG_ROOT
	LogMaxBytes int64  // TELEMETRY_LOG_MAX_MB, in MiB

	// Request limits.
	BatchMaxBytes  int64 // TELEMETRY_BATCH_MAX_BYTES
	BatchMaxEvents int   // TELEMETRY_BATCH_MAX_EVENTS
	CrashReportMax int64 // TELEMETRY_CRASH_REPORT_MAX_BYTES
	CrashLogMax    int64 // TELEMETRY_CRASH_LOG_MAX_BYTES
	CrashBodyMax   int64 // derived: report + log + 64 KiB of multipart overhead
	GroupEventCap  int   // TELEMETRY_GROUP_EVENT_CAP
	UploadSlots    int   // TELEMETRY_MAX_CONCURRENT_UPLOADS
	BatchSlots     int   // TELEMETRY_MAX_CONCURRENT_BATCHES
	// How long the body of one request may take to arrive. A slot is held while it does, so a slow client
	// must not be able to hold one for long.
	BodyReadTimeout time.Duration // TELEMETRY_BODY_READ_TIMEOUT

	BatchesPerDay       int // TELEMETRY_BATCHES_PER_DAY, per player
	GlobalCrashesPerMin int // TELEMETRY_GLOBAL_CRASHES_PER_MIN, all players together
	GlobalCrashesPerDay int // TELEMETRY_GLOBAL_CRASHES_PER_DAY, all players together

	KeepFirstEvents      int // TELEMETRY_GROUP_KEEP_FIRST
	PerPlayerGroupEvents int // TELEMETRY_PLAYER_GROUP_EVENT_CAP
	GroupLogCap          int // TELEMETRY_GROUP_LOG_CAP
	RegressionMinPlayers int // TELEMETRY_REGRESSION_MIN_PLAYERS

	// Which client versions are believed (design/36): a pattern, and the newest release published.
	VersionShape  string // TELEMETRY_VERSION_SHAPE
	NewestVersion string // TELEMETRY_NEWEST_VERSION
	BatchesPerMin int    // TELEMETRY_BATCHES_PER_MIN, per player
	EventsPerDay  int    // TELEMETRY_EVENTS_PER_DAY, per player
	CrashesPerMin int    // TELEMETRY_CRASHES_PER_MIN, per player
	CrashesPerDay int    // TELEMETRY_CRASHES_PER_DAY, per player
	ValkeyTimeout time.Duration

	// Retention.
	SweepInterval       time.Duration
	SessionRetention    time.Duration // TELEMETRY_SESSION_RETENTION_DAYS
	RollupRetention     time.Duration // TELEMETRY_ROLLUP_RETENTION_DAYS
	DeviceRetention     time.Duration // TELEMETRY_DEVICE_RETENTION_DAYS
	CrashEventRetention time.Duration // TELEMETRY_CRASH_EVENT_RETENTION_DAYS
	CrashGroupRetention time.Duration // TELEMETRY_CRASH_GROUP_RETENTION_DAYS

	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        slog.Level
}

const day = 24 * time.Hour

// Load builds the Config for mode.
func Load(mode Mode) (Config, error) {
	var problems []string
	e := env{problems: &problems}

	cfg := Config{
		ListenAddr:  e.str("TELEMETRY_LISTEN_ADDR", ":8080"),
		MetricsAddr: e.str("TELEMETRY_METRICS_ADDR", ":9090"),

		InternalAddr:   e.str("TELEMETRY_INTERNAL_ADDR", ""),
		PrivacyKeyPath: e.str("TELEMETRY_PRIVACY_KEY_PATH", ""),

		DatabaseURL: e.str("TELEMETRY_DATABASE_URL", ""),
		DBMaxConns:  int32(e.integer("TELEMETRY_DB_MAX_CONNS", 6, 1, 100)),
		ValkeyURL:   e.str("TELEMETRY_VALKEY_URL", ""),

		PlayerJWKSURL:  e.str("TELEMETRY_PLAYER_JWKS_URL", ""),
		PlayerJWKSFile: e.str("TELEMETRY_PLAYER_JWKS_FILE", ""),
		PlayerIssuer:   e.str("TELEMETRY_PLAYER_ISSUER", ""),
		PlayerAudience: e.str("TELEMETRY_PLAYER_AUDIENCE", ""),
		StaffJWKSURL:   e.str("TELEMETRY_STAFF_JWKS_URL", ""),
		StaffJWKSFile:  e.str("TELEMETRY_STAFF_JWKS_FILE", ""),
		StaffIssuer:    e.str("TELEMETRY_STAFF_ISSUER", ""),
		StaffAudience:  e.str("TELEMETRY_STAFF_AUDIENCE", ""),
		JWKSRefresh:    e.dur("TELEMETRY_JWKS_REFRESH", 30*time.Second),
		JWTClockSkew:   e.skew("TELEMETRY_JWT_CLOCK_SKEW", 30*time.Second),

		HMACKeyFile:     e.str("TELEMETRY_HMAC_KEY_FILE", ""),
		EventSchemaFile: e.str("TELEMETRY_EVENT_SCHEMA_FILE", ""),

		LogRoot:     e.str("TELEMETRY_LOG_ROOT", "/var/lib/otomo/telemetry"),
		LogMaxBytes: int64(e.integer("TELEMETRY_LOG_MAX_MB", 512, 1, 1<<20)) << 20,

		BatchMaxBytes:  int64(e.integer("TELEMETRY_BATCH_MAX_BYTES", 64<<10, 1<<10, 1<<20)),
		BatchMaxEvents: e.integer("TELEMETRY_BATCH_MAX_EVENTS", 50, 1, 500),
		CrashReportMax: int64(e.integer("TELEMETRY_CRASH_REPORT_MAX_BYTES", 64<<10, 1<<10, 1<<20)),
		CrashLogMax:    int64(e.integer("TELEMETRY_CRASH_LOG_MAX_BYTES", 256<<10, 1<<10, 4<<20)),
		GroupEventCap:  e.integer("TELEMETRY_GROUP_EVENT_CAP", 50, 1, 500),
		UploadSlots:    e.integer("TELEMETRY_MAX_CONCURRENT_UPLOADS", 4, 1, 64),
		BatchSlots:     e.integer("TELEMETRY_MAX_CONCURRENT_BATCHES", 16, 1, 256),

		BodyReadTimeout: e.dur("TELEMETRY_BODY_READ_TIMEOUT", 3*time.Second),

		BatchesPerDay:       e.integer("TELEMETRY_BATCHES_PER_DAY", 5000, 1, 10_000_000),
		GlobalCrashesPerMin: e.integer("TELEMETRY_GLOBAL_CRASHES_PER_MIN", 600, 1, 1_000_000),
		GlobalCrashesPerDay: e.integer("TELEMETRY_GLOBAL_CRASHES_PER_DAY", 20000, 1, 100_000_000),

		KeepFirstEvents:      e.integer("TELEMETRY_GROUP_KEEP_FIRST", 5, 1, 100),
		PerPlayerGroupEvents: e.integer("TELEMETRY_PLAYER_GROUP_EVENT_CAP", 3, 1, 50),
		GroupLogCap:          e.integer("TELEMETRY_GROUP_LOG_CAP", 10, 1, 500),
		RegressionMinPlayers: e.integer("TELEMETRY_REGRESSION_MIN_PLAYERS", 3, 1, 1000),

		VersionShape:  e.str("TELEMETRY_VERSION_SHAPE", ""),
		NewestVersion: e.str("TELEMETRY_NEWEST_VERSION", ""),
		BatchesPerMin: e.integer("TELEMETRY_BATCHES_PER_MIN", 20, 1, 10000),
		EventsPerDay:  e.integer("TELEMETRY_EVENTS_PER_DAY", 5000, 1, 10_000_000),
		CrashesPerMin: e.integer("TELEMETRY_CRASHES_PER_MIN", 3, 1, 1000),
		CrashesPerDay: e.integer("TELEMETRY_CRASHES_PER_DAY", 10, 1, 100000),
		ValkeyTimeout: e.dur("TELEMETRY_VALKEY_TIMEOUT", 500*time.Millisecond),

		SweepInterval:       e.dur("TELEMETRY_SWEEP_INTERVAL", time.Hour),
		SessionRetention:    time.Duration(e.integer("TELEMETRY_SESSION_RETENTION_DAYS", 90, 1, 3650)) * day,
		RollupRetention:     time.Duration(e.integer("TELEMETRY_ROLLUP_RETENTION_DAYS", 730, 1, 3650)) * day,
		DeviceRetention:     time.Duration(e.integer("TELEMETRY_DEVICE_RETENTION_DAYS", 365, 1, 3650)) * day,
		CrashEventRetention: time.Duration(e.integer("TELEMETRY_CRASH_EVENT_RETENTION_DAYS", 60, 1, 3650)) * day,
		CrashGroupRetention: time.Duration(e.integer("TELEMETRY_CRASH_GROUP_RETENTION_DAYS", 365, 1, 3650)) * day,

		ReadTimeout:     e.dur("TELEMETRY_READ_TIMEOUT", 10*time.Second),
		WriteTimeout:    e.dur("TELEMETRY_WRITE_TIMEOUT", 30*time.Second),
		IdleTimeout:     e.dur("TELEMETRY_IDLE_TIMEOUT", 120*time.Second),
		ShutdownTimeout: e.dur("TELEMETRY_SHUTDOWN_TIMEOUT", 15*time.Second),
		LogLevel:        e.level("TELEMETRY_LOG_LEVEL", slog.LevelInfo),
	}
	cfg.CrashBodyMax = cfg.CrashReportMax + cfg.CrashLogMax + 64<<10

	if cfg.DatabaseURL == "" {
		problems = append(problems, "TELEMETRY_DATABASE_URL is required")
	}

	if mode == ModeServe {
		if cfg.ValkeyURL == "" {
			problems = append(problems, "TELEMETRY_VALKEY_URL is required: the per-player rate limit and daily quota live there")
		} else if u, err := url.Parse(cfg.ValkeyURL); err != nil || u.Scheme == "" || u.Host == "" {
			problems = append(problems, "TELEMETRY_VALKEY_URL is not an absolute URL")
		}
		if cfg.HMACKeyFile == "" {
			problems = append(problems, "TELEMETRY_HMAC_KEY_FILE is required: the player id is stored only as an HMAC")
		}
		problems = append(problems, jwksPair("player", cfg.PlayerJWKSFile, cfg.PlayerJWKSURL, cfg.PlayerIssuer, cfg.PlayerAudience)...)
		problems = append(problems, jwksPair("staff", cfg.StaffJWKSFile, cfg.StaffJWKSURL, cfg.StaffIssuer, cfg.StaffAudience)...)
		if cfg.ListenAddr == cfg.MetricsAddr {
			problems = append(problems, "TELEMETRY_LISTEN_ADDR and TELEMETRY_METRICS_ADDR must differ")
		}
		if (cfg.InternalAddr == "") != (cfg.PrivacyKeyPath == "") {
			problems = append(problems, "TELEMETRY_INTERNAL_ADDR and TELEMETRY_PRIVACY_KEY_PATH are set together: the internal listener admits only that key")
		}
		if cfg.InternalAddr != "" && (cfg.InternalAddr == cfg.ListenAddr || cfg.InternalAddr == cfg.MetricsAddr) {
			problems = append(problems, "TELEMETRY_INTERNAL_ADDR must differ from TELEMETRY_LISTEN_ADDR and TELEMETRY_METRICS_ADDR")
		}
	}
	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// HMACKey reads and checks the HMAC key file: at least 32 bytes after trimming whitespace.
func HMACKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read TELEMETRY_HMAC_KEY_FILE: %w", err)
	}
	key := []byte(strings.TrimSpace(string(raw)))
	if len(key) < 32 {
		return nil, fmt.Errorf("TELEMETRY_HMAC_KEY_FILE holds %d bytes; at least 32 are required (openssl rand -hex 32)", len(key))
	}
	return key, nil
}

func jwksPair(domain, file, uri, issuer, audience string) []string {
	up := strings.ToUpper(domain)
	var problems []string
	switch {
	case file == "" && uri == "":
		problems = append(problems, fmt.Sprintf("TELEMETRY_%s_JWKS_FILE is required (TELEMETRY_%s_JWKS_URL instead, for local development only)", up, up))
	case file != "" && uri != "":
		problems = append(problems, fmt.Sprintf("set TELEMETRY_%s_JWKS_FILE or TELEMETRY_%s_JWKS_URL, not both", up, up))
	}
	if uri != "" {
		if u, err := url.Parse(uri); err != nil || u.Scheme == "" || u.Host == "" {
			problems = append(problems, fmt.Sprintf("TELEMETRY_%s_JWKS_URL %q is not an absolute URL", up, uri))
		}
	}
	if issuer == "" {
		problems = append(problems, fmt.Sprintf("TELEMETRY_%s_ISSUER is required", up))
	}
	if audience == "" {
		problems = append(problems, fmt.Sprintf("TELEMETRY_%s_AUDIENCE is required", up))
	}
	return problems
}

// env reads variables and records what is wrong with them.
type env struct{ problems *[]string }

func (e env) str(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// integer parses key as an integer in [lo, hi]; anything else is a recorded problem and the default.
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
