// Package config reads and validates the Patch service's configuration from the
// environment.
//
// Load runs once at start-up and reports every problem at once rather than stopping at
// the first, so a single start-up tells an operator everything wrong with a
// container's environment. Durations are Go duration strings ("30s", "15m") and the
// log level is a slog name (debug, info, warn, error).
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config is the fully resolved configuration. Every field is filled in by Load, from
// its environment variable or from that variable's default; no field is left for a
// caller to supply.
//
// There is deliberately no field for the staff signing key. Patch verifies the staff
// tokens that guard dev and staging manifests against Admin Auth's JWKS and never
// mints one, so the private key exists only inside PHP Admin Auth.
type Config struct {
	ListenAddr  string // PATCH_LISTEN_ADDR — the public listener
	MetricsAddr string // PATCH_METRICS_ADDR — health, metrics and pprof
	DatabaseURL string // PATCH_DATABASE_URL — the read-only patch_ro role
	// DatabaseDirectURL is Config's database as patch_ro again, but straight to Postgres
	// rather than through a transaction pooler: the release listener's LISTEN needs a server
	// session of its own (design/46 §2). Unset, the listener uses a pool connection.
	DatabaseDirectURL string // PATCH_DATABASE_DIRECT_URL
	DBMaxConns        int32  // PATCH_DB_MAX_CONNS
	BlobRoot          string // PATCH_BLOB_ROOT — Config's blob volume, mounted read-only

	// InternalAddr is the listener for internal callers only (CF-3): the server
	// manifest and its blobs, behind a D4 service key. No gateway routes to it.
	InternalAddr string // PATCH_INTERNAL_ADDR
	// SessionKeyPath is the file holding the key Session presents (patch_session.key).
	// Empty means no caller is accepted: every internal route answers 401.
	SessionKeyPath string // PATCH_SESSION_KEY_PATH
	// OpsKeyPath is the file holding the key ops presents (patch_ops.key).
	OpsKeyPath string // PATCH_OPS_KEY_PATH
	// MatchmakerKeyPath is the file holding the key the Matchmaker presents
	// (patch_matchmaker.key). It reads the server manifest and its blobs, as Session does.
	MatchmakerKeyPath string // PATCH_MATCHMAKER_KEY_PATH
	// ChatKeyPath is the file holding the key chat presents (patch_chat.key). It reads the
	// server manifest and its blobs, for chat.rules.
	ChatKeyPath string // PATCH_CHAT_KEY_PATH

	// RecordingsDatabaseURL is Patch's own database, as the writable role patch_rw. The
	// recording index lives there and nowhere else: Config's database is reached as the
	// read-only patch_ro role because a release must not be changeable from here, and a
	// recording, which has to be inserted and deleted, would break that. Empty disables
	// the recording routes entirely.
	RecordingsDatabaseURL string // PATCH_RECORDINGS_DATABASE_URL
	// RecordingsDBMaxConns is the recordings pool's share of the connection budget.
	RecordingsDBMaxConns int32 // PATCH_RECORDINGS_DB_MAX_CONNS
	// RecordingRoot is the writable volume recording bytes are stored on, as distinct
	// from BlobRoot, which is Config's and mounted read-only. Empty disables the
	// recording routes.
	RecordingRoot string // PATCH_RECORDING_ROOT
	// RecordingMaxBytes caps one recording. A larger upload is refused with
	// recording_too_large; nothing is truncated or split.
	RecordingMaxBytes int64 // PATCH_RECORDING_MAX_BYTES

	// RecordingRetention is how long a recording lives before the sweep deletes it. Zero
	// disables the sweep. Pinned recordings, recordings with an unresolved report and recordings
	// a curated list names are exempt.
	RecordingRetention time.Duration // PATCH_RECORDING_RETENTION ("30d", "720h", "0"); never below 24h
	// RecordingRetentionServer is the same for recordings a game server uploaded. Those have
	// never expired, so it defaults to 0 (keep) and an operator opts in.
	RecordingRetentionServer time.Duration // PATCH_RECORDING_RETENTION_SERVER
	// Retention of the recording tables' history (design/41 §6), pruned by the same sweep:
	// resolved reports, past days' upload counters, and the staff moderation log. Zero keeps.
	RetentionResolvedReports time.Duration // PATCH_RETENTION_RESOLVED_REPORTS
	RetentionUploadQuota     time.Duration // PATCH_RETENTION_UPLOAD_QUOTA
	RetentionModerationLog   time.Duration // PATCH_RETENTION_MODERATION_LOG
	// RecordingSweepInterval is how often the sweep runs.
	RecordingSweepInterval time.Duration // PATCH_RECORDING_SWEEP_INTERVAL
	// RecordingDiskCap is the most bytes the recording store may hold. Zero means no cap.
	RecordingDiskCap int64 // PATCH_RECORDING_DISK_CAP

	// The player upload (a peer-hosted match's host uploads its own replay). It is enabled when
	// the four host-check settings are all set; leaving them unset keeps the route off.
	PlayerRecordingMaxBytes int64         // PATCH_PLAYER_RECORDING_MAX_BYTES
	PlayerRecordingKinds    []string      // PATCH_PLAYER_RECORDING_KINDS (comma separated; empty accepts any)
	PlayerDailyUploads      int32         // PATCH_PLAYER_DAILY_UPLOADS
	PlayerDailyBytes        int64         // PATCH_PLAYER_DAILY_BYTES
	PlayerUploadMinInterval time.Duration // PATCH_PLAYER_UPLOAD_MIN_INTERVAL
	PlayerUploadConcurrency int32         // PATCH_PLAYER_UPLOAD_CONCURRENCY
	PlayerUploadTimeout     time.Duration // PATCH_PLAYER_UPLOAD_TIMEOUT
	PlayerUploadWindow      time.Duration // PATCH_PLAYER_UPLOAD_WINDOW
	PlayerReportsPerDay     int32         // PATCH_PLAYER_REPORTS_PER_DAY
	PlayerUploadMinRate     int64         // PATCH_PLAYER_UPLOAD_MIN_RATE (bytes per second)
	PlayerUploadFieldTime   time.Duration // PATCH_PLAYER_UPLOAD_FIELD_TIMEOUT
	PlayerMaxMatchDuration  time.Duration // PATCH_PLAYER_MAX_MATCH_DURATION
	AllocatorURL            string        // PATCH_ALLOCATOR_URL
	AllocatorKeyFile        string        // PATCH_ALLOCATOR_KEY_FILE (allocator_patch.key)
	MatchmakerURL           string        // PATCH_MATCHMAKER_URL
	MatchmakerKeyFile       string        // PATCH_MATCHMAKER_KEY_FILE (matchmaker_patch.key)

	// AuthKeyPath is the file holding the key Auth presents on the account-erasure hook
	// (patch_auth.key).
	AuthKeyPath string // PATCH_AUTH_KEY_PATH

	// GameServerKeyPath is the file holding the key a game server presents on the
	// recording upload and delete routes (patch_gameserver.key).
	GameServerKeyPath string // PATCH_GAMESERVER_KEY_PATH

	// The player identity domain: Auth's keys, not PHP Admin Auth's. The two
	// player-facing recording routes verify the token themselves against them, so a
	// player token is the only thing that opens "my recordings".
	//
	// The keys come from the JWKS file Auth exports (01-auth §5.2), never from a URL: a
	// file has one writer, so nothing else on the network can add a player key by
	// answering on auth's address. All three are set together or not at all.
	PlayerJWKSFile string // PATCH_PLAYER_JWKS_FILE
	PlayerIssuer   string // PATCH_PLAYER_ISSUER
	PlayerAudience string // PATCH_PLAYER_AUDIENCE

	// The staff identity domain, from 06-auth-identity-contract.md §3 and §5. Both
	// values are checked against the token's own claims, never inferred from which
	// JWKS answered. They are only needed once PAT-B6 restricts dev and staging.
	StaffJWKSURL  string // PATCH_STAFF_JWKS_URL — PHP Admin Auth's JWKS
	StaffIssuer   string // PATCH_STAFF_ISSUER
	StaffAudience string // PATCH_STAFF_AUDIENCE

	// The CDN (docs/guide/cdn.md). All optional: with PATCH_CDN_ENDPOINT empty, Patch is
	// the content service exactly as before. Any one of the others without the endpoint
	// is a typo and is reported at start-up (bucket, public address and the two key files).
	CDNEndpoint      string   // PATCH_CDN_ENDPOINT — S3 API address, e.g. https://<account>.r2.cloudflarestorage.com
	CDNBucket        string   // PATCH_CDN_BUCKET
	CDNPublicBase    string   // PATCH_CDN_PUBLIC_BASE — where clients download from, e.g. https://cdn.example.com
	CDNAccessKeyFile string   // PATCH_CDN_ACCESS_KEY_FILE — a file holding the access key id
	CDNSecretKeyFile string   // PATCH_CDN_SECRET_KEY_FILE — a file holding the secret
	CDNChannels      []string // PATCH_CDN_CHANNELS — channels whose blobs are mirrored (default live)
	CDNRedirect      bool     // PATCH_CDN_REDIRECT — false mirrors but keeps serving from Patch (default true)
	CDNConcurrency   int32    // PATCH_CDN_UPLOAD_CONCURRENCY
	CDNDisableFile   string   // PATCH_CDN_DISABLE_FILE — if this file exists, redirects stop immediately

	JWKSRefresh     time.Duration // PATCH_STAFF_JWKS_REFRESH
	JWTClockSkew    time.Duration // PATCH_JWT_CLOCK_SKEW
	PollInterval    time.Duration // PATCH_POLL_INTERVAL — used by PAT-B4's fallback poll
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        slog.Level
}

// Load builds the Config, reading each variable through the helpers below.
//
// A malformed or non-positive value is not fatal on its own: its default is used and
// the problem recorded, so the returned error names every variable that needs fixing
// at once instead of one per restart. Missing required variables are collected the
// same way.
func Load() (Config, error) {
	var problems []string

	cfg := Config{
		ListenAddr:               stringVar("PATCH_LISTEN_ADDR", ":8080"),
		MetricsAddr:              stringVar("PATCH_METRICS_ADDR", ":9090"),
		DatabaseURL:              stringVar("PATCH_DATABASE_URL", ""),
		DatabaseDirectURL:        stringVar("PATCH_DATABASE_DIRECT_URL", ""),
		BlobRoot:                 stringVar("PATCH_BLOB_ROOT", ""),
		InternalAddr:             stringVar("PATCH_INTERNAL_ADDR", ":8081"),
		SessionKeyPath:           stringVar("PATCH_SESSION_KEY_PATH", ""),
		OpsKeyPath:               stringVar("PATCH_OPS_KEY_PATH", ""),
		MatchmakerKeyPath:        stringVar("PATCH_MATCHMAKER_KEY_PATH", ""),
		ChatKeyPath:              stringVar("PATCH_CHAT_KEY_PATH", ""),
		GameServerKeyPath:        stringVar("PATCH_GAMESERVER_KEY_PATH", ""),
		AuthKeyPath:              stringVar("PATCH_AUTH_KEY_PATH", ""),
		AllocatorURL:             stringVar("PATCH_ALLOCATOR_URL", ""),
		AllocatorKeyFile:         stringVar("PATCH_ALLOCATOR_KEY_FILE", ""),
		MatchmakerURL:            stringVar("PATCH_MATCHMAKER_URL", ""),
		MatchmakerKeyFile:        stringVar("PATCH_MATCHMAKER_KEY_FILE", ""),
		PlayerRecordingKinds:     listVar("PATCH_PLAYER_RECORDING_KINDS", nil),
		RecordingsDatabaseURL:    stringVar("PATCH_RECORDINGS_DATABASE_URL", ""),
		RecordingRoot:            stringVar("PATCH_RECORDING_ROOT", ""),
		PlayerJWKSFile:           stringVar("PATCH_PLAYER_JWKS_FILE", ""),
		PlayerIssuer:             stringVar("PATCH_PLAYER_ISSUER", ""),
		PlayerAudience:           stringVar("PATCH_PLAYER_AUDIENCE", ""),
		StaffJWKSURL:             stringVar("PATCH_STAFF_JWKS_URL", ""),
		StaffIssuer:              stringVar("PATCH_STAFF_ISSUER", "https://admin-auth.otomo.internal"),
		StaffAudience:            stringVar("PATCH_STAFF_AUDIENCE", "otomo:staff"),
		DBMaxConns:               intVar("PATCH_DB_MAX_CONNS", 4, &problems),
		RecordingsDBMaxConns:     intVar("PATCH_RECORDINGS_DB_MAX_CONNS", 4, &problems),
		CDNEndpoint:              stringVar("PATCH_CDN_ENDPOINT", ""),
		CDNBucket:                stringVar("PATCH_CDN_BUCKET", ""),
		CDNPublicBase:            strings.TrimRight(stringVar("PATCH_CDN_PUBLIC_BASE", ""), "/"),
		CDNAccessKeyFile:         stringVar("PATCH_CDN_ACCESS_KEY_FILE", ""),
		CDNSecretKeyFile:         stringVar("PATCH_CDN_SECRET_KEY_FILE", ""),
		CDNChannels:              listVar("PATCH_CDN_CHANNELS", []string{"live"}),
		CDNRedirect:              boolVar("PATCH_CDN_REDIRECT", true, &problems),
		CDNConcurrency:           intVar("PATCH_CDN_UPLOAD_CONCURRENCY", 2, &problems),
		CDNDisableFile:           stringVar("PATCH_CDN_DISABLE_FILE", ""),
		RecordingMaxBytes:        int64Var("PATCH_RECORDING_MAX_BYTES", 64<<20, &problems),
		RecordingRetention:       retentionVar("PATCH_RECORDING_RETENTION", 30*24*time.Hour, &problems),
		RecordingRetentionServer: retentionVar("PATCH_RECORDING_RETENTION_SERVER", 0, &problems),
		RetentionResolvedReports: retentionVar("PATCH_RETENTION_RESOLVED_REPORTS", 180*24*time.Hour, &problems),
		RetentionUploadQuota:     retentionVar("PATCH_RETENTION_UPLOAD_QUOTA", 30*24*time.Hour, &problems),
		RetentionModerationLog:   retentionVar("PATCH_RETENTION_MODERATION_LOG", 0, &problems),
		PlayerUploadMinRate:      int64Var("PATCH_PLAYER_UPLOAD_MIN_RATE", 128<<10, &problems),
		PlayerUploadFieldTime:    durVar("PATCH_PLAYER_UPLOAD_FIELD_TIMEOUT", 20*time.Second, &problems),
		PlayerMaxMatchDuration:   durVar("PATCH_PLAYER_MAX_MATCH_DURATION", 6*time.Hour, &problems),
		RecordingSweepInterval:   durVar("PATCH_RECORDING_SWEEP_INTERVAL", 10*time.Minute, &problems),
		RecordingDiskCap:         nonNegInt64Var("PATCH_RECORDING_DISK_CAP", 10<<30, &problems),
		PlayerRecordingMaxBytes:  int64Var("PATCH_PLAYER_RECORDING_MAX_BYTES", 8<<20, &problems),
		PlayerDailyUploads:       intVar("PATCH_PLAYER_DAILY_UPLOADS", 20, &problems),
		PlayerDailyBytes:         int64Var("PATCH_PLAYER_DAILY_BYTES", 64<<20, &problems),
		PlayerUploadMinInterval:  durVar("PATCH_PLAYER_UPLOAD_MIN_INTERVAL", 10*time.Second, &problems),
		PlayerUploadConcurrency:  intVar("PATCH_PLAYER_UPLOAD_CONCURRENCY", 8, &problems),
		PlayerUploadTimeout:      durVar("PATCH_PLAYER_UPLOAD_TIMEOUT", 2*time.Minute, &problems),
		PlayerUploadWindow:       durVar("PATCH_PLAYER_UPLOAD_WINDOW", 24*time.Hour, &problems),
		PlayerReportsPerDay:      intVar("PATCH_PLAYER_REPORTS_PER_DAY", 20, &problems),
		JWKSRefresh:              durVar("PATCH_STAFF_JWKS_REFRESH", 30*time.Second, &problems),
		JWTClockSkew:             skewVar("PATCH_JWT_CLOCK_SKEW", 30*time.Second, &problems),
		PollInterval:             durVar("PATCH_POLL_INTERVAL", 60*time.Second, &problems),
		ReadTimeout:              durVar("PATCH_READ_TIMEOUT", 10*time.Second, &problems),
		WriteTimeout:             durVar("PATCH_WRITE_TIMEOUT", 30*time.Second, &problems),
		IdleTimeout:              durVar("PATCH_IDLE_TIMEOUT", 120*time.Second, &problems),
		ShutdownTimeout:          durVar("PATCH_SHUTDOWN_TIMEOUT", 15*time.Second, &problems),
		LogLevel:                 levelVar("PATCH_LOG_LEVEL", slog.LevelInfo, &problems),
	}

	// Patch owns no schema and runs no migrate command, so every requirement is a
	// serve requirement.
	if cfg.DatabaseURL == "" {
		problems = append(problems, "PATCH_DATABASE_URL is required")
	}
	if cfg.BlobRoot == "" {
		problems = append(problems, "PATCH_BLOB_ROOT is required")
	}
	if cfg.StaffJWKSURL == "" {
		problems = append(problems, "PATCH_STAFF_JWKS_URL is required")
	} else if u, err := url.Parse(cfg.StaffJWKSURL); err != nil || u.Scheme == "" || u.Host == "" {
		// A JWKS URL with a typo in it is indistinguishable from PHP Admin Auth being
		// down once the process is running. Checking the shape here turns that into a
		// start-up error.
		problems = append(problems, fmt.Sprintf("PATCH_STAFF_JWKS_URL %q is not an absolute URL", cfg.StaffJWKSURL))
	}

	// Recordings are opt-in as a pair. Half of the pair is never a valid state: a
	// database with no volume, or a volume with no index, would register routes that
	// could not answer, and a route that exists and always fails is worse than one that
	// 404s. A deployment that turns recordings on sets both.
	recordingsOn := cfg.RecordingsDatabaseURL != ""
	if recordingsOn != (cfg.RecordingRoot != "") {
		problems = append(problems,
			"PATCH_RECORDINGS_DATABASE_URL and PATCH_RECORDING_ROOT must be set together")
	}
	if cfg.RecordingRoot != "" && cfg.RecordingMaxBytes <= 0 {
		problems = append(problems, "PATCH_RECORDING_MAX_BYTES must be positive when recordings are enabled")
	}
	if recordingsOn {
		// The player-facing routes are only reachable with a player token, so enabling
		// recordings without the player domain would publish a list nobody can call.
		if cfg.PlayerJWKSFile == "" || cfg.PlayerIssuer == "" || cfg.PlayerAudience == "" {
			problems = append(problems,
				"PATCH_PLAYER_JWKS_FILE, PATCH_PLAYER_ISSUER and PATCH_PLAYER_AUDIENCE are required when recordings are enabled")
		}
	}
	// The player upload is on when its four host-check settings are all set. Half of them is a
	// typo: an upload that cannot verify the host must not be accepted, and a route that exists
	// and always answers 503 is worse than one that does not exist.
	if n := countSet(cfg.AllocatorURL, cfg.AllocatorKeyFile, cfg.MatchmakerURL, cfg.MatchmakerKeyFile); n != 0 {
		if n != 4 {
			problems = append(problems,
				"PATCH_ALLOCATOR_URL, PATCH_ALLOCATOR_KEY_FILE, PATCH_MATCHMAKER_URL and PATCH_MATCHMAKER_KEY_FILE must be set together")
		}
		if !recordingsOn {
			problems = append(problems, "player replay uploads need PATCH_RECORDINGS_DATABASE_URL and PATCH_RECORDING_ROOT")
		}
		if cfg.PlayerRecordingMaxBytes > cfg.RecordingMaxBytes {
			problems = append(problems, "PATCH_PLAYER_RECORDING_MAX_BYTES must not exceed PATCH_RECORDING_MAX_BYTES")
		}
		if cfg.PlayerUploadWindow+cfg.PlayerMaxMatchDuration > 7*24*time.Hour {
			problems = append(problems, "PATCH_PLAYER_UPLOAD_WINDOW plus PATCH_PLAYER_MAX_MATCH_DURATION must not exceed 7 days")
		}
		if cfg.PlayerDailyBytes < cfg.PlayerRecordingMaxBytes {
			problems = append(problems, "PATCH_PLAYER_DAILY_BYTES must allow at least one maximum-size upload")
		}
		for _, k := range cfg.PlayerRecordingKinds {
			if !kindPattern.MatchString(k) {
				problems = append(problems, fmt.Sprintf("PATCH_PLAYER_RECORDING_KINDS entry %q is not a format string", k))
			}
		}
	}
	// The player pair is a pair: one without the others is a typo, and a partially
	// configured verifier would accept nothing (a fail-closed 401 per request) rather
	// than fail at start-up where somebody would see it.
	if n := countSet(cfg.PlayerJWKSFile, cfg.PlayerIssuer, cfg.PlayerAudience); n != 0 && n != 3 {
		problems = append(problems,
			"PATCH_PLAYER_JWKS_FILE, PATCH_PLAYER_ISSUER and PATCH_PLAYER_AUDIENCE must be set together")
	}
	if cfg.PlayerJWKSFile != "" {
		if !filepath.IsAbs(cfg.PlayerJWKSFile) {
			// A relative path would resolve against the container's working directory,
			// which is not where the mount is; that is a typo, not a choice.
			problems = append(problems, fmt.Sprintf("PATCH_PLAYER_JWKS_FILE %q is not an absolute path", cfg.PlayerJWKSFile))
		}
		if cfg.PlayerIssuer == cfg.StaffIssuer {
			// One JWKS serving both domains would make a staff token a valid player token
			// (and the reverse), which is the confusion Session's config refuses for the
			// same reason.
			problems = append(problems,
				"PATCH_PLAYER_ISSUER and PATCH_STAFF_ISSUER are the same issuer; player and staff tokens must be distinguishable")
		}
	}

	problems = append(problems, cdnProblems(cfg)...)

	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// CDNEnabled reports whether a CDN endpoint is configured. It is the one switch between
// Patch as the content service and Patch mirroring to a CDN.
func (c Config) CDNEnabled() bool {
	return c.CDNEndpoint != ""
}

// cdnProblems validates the CDN settings as a group: either none is set, or every
// required one is, and each is well formed.
func cdnProblems(cfg Config) []string {
	var p []string
	if cfg.CDNEndpoint == "" {
		for name, v := range map[string]string{
			"PATCH_CDN_BUCKET":          cfg.CDNBucket,
			"PATCH_CDN_PUBLIC_BASE":     cfg.CDNPublicBase,
			"PATCH_CDN_ACCESS_KEY_FILE": cfg.CDNAccessKeyFile,
			"PATCH_CDN_SECRET_KEY_FILE": cfg.CDNSecretKeyFile,
		} {
			if v != "" {
				p = append(p, name+" is set but PATCH_CDN_ENDPOINT is not")
			}
		}
		return p
	}
	if u, err := url.Parse(cfg.CDNEndpoint); err != nil || u.Scheme != "https" || u.Host == "" {
		p = append(p, fmt.Sprintf("PATCH_CDN_ENDPOINT %q is not an absolute https URL", cfg.CDNEndpoint))
	}
	if cfg.CDNBucket == "" {
		p = append(p, "PATCH_CDN_BUCKET is required with PATCH_CDN_ENDPOINT")
	}
	if u, err := url.Parse(cfg.CDNPublicBase); err != nil || u.Scheme != "https" || u.Host == "" {
		p = append(p, fmt.Sprintf("PATCH_CDN_PUBLIC_BASE %q is not an absolute https URL", cfg.CDNPublicBase))
	} else if strings.Contains(u.Path, "/patch/") {
		// Redirecting a blob to an address under Patch own route would loop.
		p = append(p, "PATCH_CDN_PUBLIC_BASE must be the CDN address, not a Patch route")
	}
	for name, path := range map[string]string{
		"PATCH_CDN_ACCESS_KEY_FILE": cfg.CDNAccessKeyFile,
		"PATCH_CDN_SECRET_KEY_FILE": cfg.CDNSecretKeyFile,
	} {
		if path == "" {
			p = append(p, name+" is required with PATCH_CDN_ENDPOINT")
		} else if !strings.HasPrefix(path, "/") && !filepath.IsAbs(path) {
			p = append(p, fmt.Sprintf("%s %q is not an absolute path", name, path))
		}
	}
	if cfg.CDNDisableFile != "" && !strings.HasPrefix(cfg.CDNDisableFile, "/") && !filepath.IsAbs(cfg.CDNDisableFile) {
		p = append(p, fmt.Sprintf("PATCH_CDN_DISABLE_FILE %q is not an absolute path", cfg.CDNDisableFile))
	}
	for _, ch := range cfg.CDNChannels {
		if ch != "live" && ch != "staging" && ch != "dev" {
			p = append(p, fmt.Sprintf("PATCH_CDN_CHANNELS names unknown channel %q", ch))
		}
	}
	return p
}

// listVar reads a comma-separated list; empty or unset gives def.
func listVar(key string, def []string) []string {
	raw := os.Getenv(key)
	if strings.TrimSpace(raw) == "" {
		return def
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return def
	}
	return out
}

// boolVar parses key as a boolean, recording a problem and returning def when it is not.
func boolVar(key string, def bool, problems *[]string) bool {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a boolean", key, raw))
		return def
	}
	return b
}

// LoadRecordingsDatabase is Load for the migrate command: the recordings DSN and the log
// level, and nothing else.
//
// `patch migrate` has to run on a fresh host before the recording volume exists, before
// Admin Auth's JWKS answers and before any service key is generated, so it must not read
// the rest of the environment. Reading only what it uses also means a broken
// PATCH_BLOB_ROOT cannot stop a schema migration.
func LoadRecordingsDatabase() (Config, error) {
	var problems []string

	cfg := Config{
		RecordingsDatabaseURL: stringVar("PATCH_RECORDINGS_DATABASE_URL", ""),
		DBMaxConns:            intVar("PATCH_DB_MAX_CONNS", 4, &problems),
		LogLevel:              levelVar("PATCH_LOG_LEVEL", slog.LevelInfo, &problems),
	}
	if cfg.RecordingsDatabaseURL == "" {
		problems = append(problems, "PATCH_RECORDINGS_DATABASE_URL is required to migrate")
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

// int64Var parses key as a positive int64, recording a problem and returning def when it
// is not. It exists for byte counts, which do not fit the int32 intVar is written for.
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

// countSet reports how many of values are non-empty. It makes "all three or none" a single
// comparison rather than three, so a new member of a group cannot be added to two checks
// and forgotten in the third.
func countSet(values ...string) int {
	n := 0
	for _, v := range values {
		if v != "" {
			n++
		}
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

// skewVar is durVar for PATCH_JWT_CLOCK_SKEW, with the one difference that zero is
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

// PlayerUploadEnabled reports whether the player replay upload is configured.
func (c Config) PlayerUploadEnabled() bool {
	return c.AllocatorURL != "" && c.MatchmakerURL != "" && c.AllocatorKeyFile != "" && c.MatchmakerKeyFile != ""
}

// kindPattern mirrors recording.ValidateKind; config does not import the recording package.
var kindPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

// nonNegInt64Var is int64Var that also accepts 0, which these settings use for "no cap".
func nonNegInt64Var(key string, def int64, problems *[]string) int64 {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a non-negative integer", key, raw))
		return def
	}
	return n
}

// minRetention is the shortest retention accepted. Deleting on a schedule cannot be undone, so
// "30m" typed for "30d" is a configuration error and not a purge.
const minRetention = 24 * time.Hour

// retentionVar parses a retention period: a Go duration ("720h"), a whole number of days
// ("30d"), or 0 to keep everything. A non-zero value below 24 hours is refused.
func retentionVar(key string, def time.Duration, problems *[]string) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	if raw == "0" {
		return 0
	}
	if days, ok := strings.CutSuffix(raw, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 || n > 3650 {
			*problems = append(*problems, fmt.Sprintf("%s %q is not a number of days between 1 and 3650", key, raw))
			return def
		}
		return time.Duration(n) * 24 * time.Hour
	}
	d, err := time.ParseDuration(raw)
	if err == nil && d > 0 && d < minRetention {
		*problems = append(*problems, fmt.Sprintf("%s %q is below the 24h minimum (use 0 to keep everything)", key, raw))
		return def
	}
	if err != nil || d <= 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a duration, a number of days (30d) or 0", key, raw))
		return def
	}
	return d
}
