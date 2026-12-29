// Package config reads and validates the service's configuration from the
// environment.
//
// Load runs once per command and reports every problem at once rather than stopping
// at the first, so a single start-up tells an operator everything wrong with a
// container's environment. Durations are Go duration strings ("30s", "15m") and the
// log level is a slog name (debug, info, warn, error).
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Mode names the command a configuration is being loaded for. It matters because the
// commands need different things: only serve needs a blob volume to write into.
type Mode string

const (
	ModeServe   Mode = "serve"   // long-running HTTP service
	ModeMigrate Mode = "migrate" // one-shot schema migration
)

// Config is the fully resolved configuration for one command. Every field is filled
// in by Load, from its environment variable or from that variable's default; no field
// is left for a caller to supply.
//
// There is deliberately no field for the staff signing key. Config verifies tokens
// against a JWKS endpoint and never mints one, so the private key exists only inside
// PHP Admin Auth — the service cannot sign even if it is compromised.
type Config struct {
	ListenAddr  string // CONFIG_LISTEN_ADDR — the public listener
	MetricsAddr string // CONFIG_METRICS_ADDR — health, metrics and pprof
	// InternalAddr is the internal API listener (CONFIG_INTERNAL_ADDR): the release
	// bundle route, authenticated by a D4 service key. It is separate from MetricsAddr
	// because that listener is deliberately unauthenticated, and mixing the two trust
	// levels on one port is how a pprof endpoint ends up reachable from a game server.
	InternalAddr string
	DatabaseURL  string // CONFIG_DATABASE_URL
	DBMaxConns   int32  // CONFIG_DB_MAX_CONNS
	// DatabaseReadURL is a read replica of the same database (CONFIG_DATABASE_READ_URL). Only
	// the bundle route reads it, because what it reads (a release and the namespaces it
	// selects) never changes once written; a release the replica has not received yet is
	// read from the primary. Unset, every read goes to DatabaseURL (design/46 §2).
	DatabaseReadURL string
	DBReadMaxConns  int32  // CONFIG_DB_READ_MAX_CONNS
	BlobRoot        string // CONFIG_BLOB_ROOT — the volume shared with Patch's nginx

	// GameserverKeyPath is CONFIG_GAMESERVER_KEY_PATH: the D4 key a game server
	// presents to read a release bundle. Empty means no key is configured, and the
	// route then refuses game servers — the service still starts, because a deployment
	// that does not run game servers has no use for the key.
	GameserverKeyPath string

	// ServiceKeyPath is CONFIG_SERVICE_KEY_PATH: the D4 key an otomo service presents to
	// read the server-audience configuration it enforces. Empty means no service key is
	// configured; a deployment with no economy has nothing to mount.
	ServiceKeyPath string

	// ApprovalChannels is CONFIG_APPROVAL_CHANNELS, a comma-separated list of channels
	// (dev, staging, live) on which a non-admin's direct publish, promote and rollback is
	// refused with 403 approval_required in favour of a proposal. Empty, the default,
	// leaves every route as it was.
	ApprovalChannels []string

	// BundleMaxBytes is the ceiling on one release bundle artefact.
	// CONFIG_BUNDLE_MAX_BYTES; 512 MiB by default, because Cloudflare's cache will not
	// hold an object larger than that and the bundle is meant to be cacheable.
	BundleMaxBytes int64

	// MaxPackBytes is the largest content pack body POST /packs will read.
	// CONFIG_MAX_PACK_BYTES; design/02-config.md §7 permits 512 MiB.
	MaxPackBytes int64

	// MaxAssetBytes is the largest asset a chunked upload session may declare
	// (CONFIG_MAX_ASSET_BYTES, 4 GiB by default; design/02-config.md §4c). No single request
	// carries more than UploadChunkMaxBytes (CONFIG_UPLOAD_CHUNK_MAX_BYTES, 64 MiB), and a
	// session nobody touches for UploadTTL (CONFIG_UPLOAD_TTL, 24h) is swept with its bytes
	// every UploadSweepInterval (CONFIG_UPLOAD_SWEEP_INTERVAL, 10m).
	MaxAssetBytes       int64
	UploadChunkMaxBytes int64
	UploadTTL           time.Duration
	UploadSweepInterval time.Duration

	// The staff identity domain, from 06-auth-identity-contract.md §3 and §5. Both
	// values are checked against the token's own claims, never inferred from which
	// JWKS answered.
	StaffJWKSURL  string // CONFIG_STAFF_JWKS_URL — PHP Admin Auth's JWKS
	StaffIssuer   string // CONFIG_STAFF_ISSUER
	StaffAudience string // CONFIG_STAFF_AUDIENCE

	JWKSRefresh     time.Duration // CONFIG_STAFF_JWKS_REFRESH
	JWTClockSkew    time.Duration // CONFIG_JWT_CLOCK_SKEW
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        slog.Level
}

// Load builds the Config for mode, reading each variable through the helpers below.
//
// A malformed or non-positive value is not fatal on its own: its default is used and
// the problem recorded, so the returned error names every variable that needs fixing
// at once instead of one per restart. Missing required variables are collected the
// same way.
func Load(mode Mode) (Config, error) {
	var problems []string

	cfg := Config{
		ListenAddr:        stringVar("CONFIG_LISTEN_ADDR", ":8080"),
		MetricsAddr:       stringVar("CONFIG_METRICS_ADDR", ":9090"),
		InternalAddr:      stringVar("CONFIG_INTERNAL_ADDR", ":8081"),
		DatabaseURL:       stringVar("CONFIG_DATABASE_URL", ""),
		BlobRoot:          stringVar("CONFIG_BLOB_ROOT", "/var/lib/otomo/blobs"),
		GameserverKeyPath: stringVar("CONFIG_GAMESERVER_KEY_PATH", ""),
		ServiceKeyPath:    stringVar("CONFIG_SERVICE_KEY_PATH", ""),
		StaffJWKSURL:      stringVar("CONFIG_STAFF_JWKS_URL", ""),
		StaffIssuer:       stringVar("CONFIG_STAFF_ISSUER", ""),
		StaffAudience:     stringVar("CONFIG_STAFF_AUDIENCE", ""),
		DBMaxConns:        intVar("CONFIG_DB_MAX_CONNS", 8, &problems),
		DatabaseReadURL:   stringVar("CONFIG_DATABASE_READ_URL", ""),
		DBReadMaxConns:    intVar("CONFIG_DB_READ_MAX_CONNS", 4, &problems),
		MaxPackBytes:      int64Var("CONFIG_MAX_PACK_BYTES", 536870912, &problems),
		BundleMaxBytes:    int64Var("CONFIG_BUNDLE_MAX_BYTES", 536870912, &problems),

		MaxAssetBytes:       int64Var("CONFIG_MAX_ASSET_BYTES", 4<<30, &problems),
		UploadChunkMaxBytes: int64Var("CONFIG_UPLOAD_CHUNK_MAX_BYTES", 64<<20, &problems),
		UploadTTL:           durVar("CONFIG_UPLOAD_TTL", 24*time.Hour, &problems),
		UploadSweepInterval: durVar("CONFIG_UPLOAD_SWEEP_INTERVAL", 10*time.Minute, &problems),
		JWKSRefresh:         durVar("CONFIG_STAFF_JWKS_REFRESH", 30*time.Second, &problems),
		JWTClockSkew:        skewVar("CONFIG_JWT_CLOCK_SKEW", 30*time.Second, &problems),
		ReadTimeout:         durVar("CONFIG_READ_TIMEOUT", 10*time.Second, &problems),
		WriteTimeout:        durVar("CONFIG_WRITE_TIMEOUT", 30*time.Second, &problems),
		IdleTimeout:         durVar("CONFIG_IDLE_TIMEOUT", 120*time.Second, &problems),
		ShutdownTimeout:     durVar("CONFIG_SHUTDOWN_TIMEOUT", 15*time.Second, &problems),
		LogLevel:            levelVar("CONFIG_LOG_LEVEL", slog.LevelInfo, &problems),
	}

	cfg.ApprovalChannels = channelList("CONFIG_APPROVAL_CHANNELS", &problems)

	if cfg.DatabaseURL == "" {
		problems = append(problems, "CONFIG_DATABASE_URL is required")
	}
	if mode == ModeServe {
		if cfg.StaffJWKSURL == "" {
			problems = append(problems, "CONFIG_STAFF_JWKS_URL is required")
		}
		if cfg.StaffIssuer == "" {
			problems = append(problems, "CONFIG_STAFF_ISSUER is required")
		}
		if cfg.StaffAudience == "" {
			problems = append(problems, "CONFIG_STAFF_AUDIENCE is required")
		}
		if cfg.BlobRoot == "" {
			problems = append(problems, "CONFIG_BLOB_ROOT is required")
		}
	}
	if cfg.StaffJWKSURL != "" {
		// A JWKS URL with a typo in it is indistinguishable from PHP Admin Auth being
		// down once the process is running: both leave the service 401ing every staff
		// request. Checking the shape here turns that into a start-up error.
		if u, err := url.Parse(cfg.StaffJWKSURL); err != nil || u.Scheme == "" || u.Host == "" {
			problems = append(problems, fmt.Sprintf("CONFIG_STAFF_JWKS_URL %q is not an absolute URL", cfg.StaffJWKSURL))
		}
	}
	for _, k := range []struct{ name, path string }{
		{"CONFIG_GAMESERVER_KEY_PATH", cfg.GameserverKeyPath},
		{"CONFIG_SERVICE_KEY_PATH", cfg.ServiceKeyPath},
	} {
		if k.path != "" && !filepath.IsAbs(k.path) {
			// A relative path would be resolved against the container's working directory,
			// which is not the one an operator is looking at when they debug why every game
			// server gets a 401.
			problems = append(problems, fmt.Sprintf("%s %q must be an absolute path", k.name, k.path))
		}
	}
	if cfg.GameserverKeyPath != "" && cfg.ServiceKeyPath != "" && cfg.GameserverKeyPath == cfg.ServiceKeyPath {
		// Two roles must never share one key file: the whole point of the split is that a
		// leaked game-server key cannot read the platform's own configuration.
		problems = append(problems, "CONFIG_GAMESERVER_KEY_PATH and CONFIG_SERVICE_KEY_PATH name the same file; each role needs its own key")
	}

	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// channelList parses a comma-separated list of release channels. Blank entries are
// ignored, a duplicate is collapsed, and an unknown channel is a problem rather than a
// silently dead entry: a typo here would leave a channel unprotected.
func channelList(key string, problems *[]string) []string {
	raw := os.Getenv(key)
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		ch := strings.TrimSpace(part)
		if ch == "" || seen[ch] {
			continue
		}
		if ch != "dev" && ch != "staging" && ch != "live" {
			*problems = append(*problems, fmt.Sprintf("%s %q: %q is not a channel (dev, staging, live)", key, raw, ch))
			continue
		}
		seen[ch] = true
		out = append(out, ch)
	}
	return out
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

// intVar parses key as a positive int32, recording a problem and returning def when
// it is not. Zero and negative values are rejected: neither makes sense for a count
// of connections.
func intVar(key string, def int32, problems *[]string) int32 {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || n <= 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a positive integer", key, raw))
		return def
	}
	return int32(n)
}

// int64Var parses key as a positive int64, recording a problem and returning def when
// it is not. It is intVar for byte counts, which are larger than a connection count
// can be. Zero and negative values are rejected for the same reason.
func int64Var(key string, def int64, problems *[]string) int64 {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a positive integer", key, raw))
		return def
	}
	return n
}

// durVar parses key as a positive Go duration ("30s", "15m"), recording a problem
// and returning def when it is not. A zero or negative timeout is rejected rather
// than passed to net/http, where it would mean "no timeout" rather than "instant".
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

// skewVar is durVar for CONFIG_JWT_CLOCK_SKEW, with the one difference that zero is
// accepted. It has to be: a deployment whose containers share a clock source has no
// use for leeway, and refusing 0 would force it to state a small nonzero value that
// means something different from what it intends. Timeouts keep the positive-only
// rule, because there 0 means "no timeout" rather than "no leeway".
func skewVar(key string, def time.Duration, problems *[]string) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a duration", key, raw))
		return def
	}
	if d < 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q must not be negative", key, raw))
		return def
	}
	return d
}

// levelVar parses key as a slog level name, recording a problem and returning def
// when it is not. Go's own UnmarshalText defines the accepted spellings, so this
// accepts exactly what slog accepts and nothing extra.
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
