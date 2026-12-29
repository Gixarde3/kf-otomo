package config

import (
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// setAll clears every variable Load reads, so a test sees only what it sets and does
// not inherit a developer's shell. t.Setenv restores the previous values afterwards
// and marks the test as one that may not run in parallel, which is correct here:
// Load reads the process environment.
func setAll(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"PATCH_LISTEN_ADDR", "PATCH_METRICS_ADDR", "PATCH_DATABASE_URL",
		"PATCH_DB_MAX_CONNS", "PATCH_BLOB_ROOT", "PATCH_STAFF_JWKS_URL",
		"PATCH_STAFF_ISSUER", "PATCH_STAFF_AUDIENCE", "PATCH_STAFF_JWKS_REFRESH",
		"PATCH_JWT_CLOCK_SKEW", "PATCH_POLL_INTERVAL", "PATCH_READ_TIMEOUT",
		"PATCH_WRITE_TIMEOUT", "PATCH_IDLE_TIMEOUT", "PATCH_SHUTDOWN_TIMEOUT",
		"PATCH_LOG_LEVEL",
		"PATCH_SESSION_KEY_PATH", "PATCH_OPS_KEY_PATH", "PATCH_GAMESERVER_KEY_PATH",
		"PATCH_MATCHMAKER_KEY_PATH", "PATCH_CHAT_KEY_PATH",
		"PATCH_RECORDINGS_DATABASE_URL", "PATCH_RECORDINGS_DB_MAX_CONNS",
		"PATCH_RECORDING_ROOT", "PATCH_RECORDING_MAX_BYTES",
		"PATCH_PLAYER_JWKS_FILE", "PATCH_PLAYER_ISSUER", "PATCH_PLAYER_AUDIENCE",
		"PATCH_RECORDING_RETENTION", "PATCH_RECORDING_SWEEP_INTERVAL", "PATCH_RECORDING_DISK_CAP",
		"PATCH_PLAYER_RECORDING_MAX_BYTES", "PATCH_PLAYER_RECORDING_KINDS", "PATCH_PLAYER_DAILY_UPLOADS",
		"PATCH_PLAYER_DAILY_BYTES", "PATCH_PLAYER_UPLOAD_MIN_INTERVAL", "PATCH_PLAYER_UPLOAD_CONCURRENCY",
		"PATCH_PLAYER_UPLOAD_TIMEOUT", "PATCH_PLAYER_UPLOAD_WINDOW", "PATCH_PLAYER_REPORTS_PER_DAY",
		"PATCH_ALLOCATOR_URL", "PATCH_ALLOCATOR_KEY_FILE", "PATCH_MATCHMAKER_URL", "PATCH_MATCHMAKER_KEY_FILE",
		"PATCH_AUTH_KEY_PATH", "PATCH_RECORDING_RETENTION_SERVER", "PATCH_PLAYER_UPLOAD_MIN_RATE",
		"PATCH_PLAYER_UPLOAD_FIELD_TIMEOUT", "PATCH_PLAYER_MAX_MATCH_DURATION",
		"PATCH_CDN_ENDPOINT", "PATCH_CDN_BUCKET", "PATCH_CDN_PUBLIC_BASE",
		"PATCH_CDN_ACCESS_KEY_FILE", "PATCH_CDN_SECRET_KEY_FILE", "PATCH_CDN_CHANNELS",
		"PATCH_CDN_REDIRECT", "PATCH_CDN_UPLOAD_CONCURRENCY", "PATCH_CDN_DISABLE_FILE",
	} {
		t.Setenv(key, "")
	}
}

// serveEnv is the smallest environment that satisfies Load.
func serveEnv(t *testing.T) {
	t.Helper()
	setAll(t)
	t.Setenv("PATCH_DATABASE_URL", "postgres://patch_ro@postgres/config")
	t.Setenv("PATCH_BLOB_ROOT", "/var/lib/otomo/blobs")
	t.Setenv("PATCH_STAFF_JWKS_URL", "http://php-admin/.well-known/jwks.json")
}

func TestLoadDefaults(t *testing.T) {
	serveEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}

	want := Config{
		ListenAddr:  ":8080",
		MetricsAddr: ":9090",
		DatabaseURL: "postgres://patch_ro@postgres/config",
		DBMaxConns:  4,
		BlobRoot:    "/var/lib/otomo/blobs",
		// The recording defaults are present even when recordings are off: they are what
		// a deployment that turns recordings on gets without saying anything.
		RecordingsDBMaxConns: 4,
		RecordingMaxBytes:    64 << 20,
		// Recorded content and the player upload: defaults a deployment gets by turning them on.
		RecordingRetention:       30 * 24 * time.Hour,
		RetentionResolvedReports: 180 * 24 * time.Hour,
		RetentionUploadQuota:     30 * 24 * time.Hour,
		RecordingSweepInterval:   10 * time.Minute,
		RecordingDiskCap:         10 << 30,
		PlayerRecordingMaxBytes:  8 << 20,
		PlayerDailyUploads:       20,
		PlayerDailyBytes:         64 << 20,
		PlayerUploadMinInterval:  10 * time.Second,
		PlayerUploadConcurrency:  8,
		PlayerUploadTimeout:      2 * time.Minute,
		PlayerUploadWindow:       24 * time.Hour,
		PlayerReportsPerDay:      20,
		PlayerUploadMinRate:      128 << 10,
		PlayerUploadFieldTime:    20 * time.Second,
		PlayerMaxMatchDuration:   6 * time.Hour,
		InternalAddr:             ":8081",
		StaffJWKSURL:             "http://php-admin/.well-known/jwks.json",
		StaffIssuer:              "https://admin-auth.otomo.internal",
		StaffAudience:            "otomo:staff",
		JWKSRefresh:              30 * time.Second,
		JWTClockSkew:             30 * time.Second,
		PollInterval:             60 * time.Second,
		ReadTimeout:              10 * time.Second,
		WriteTimeout:             30 * time.Second,
		IdleTimeout:              120 * time.Second,
		ShutdownTimeout:          15 * time.Second,
		LogLevel:                 slog.LevelInfo,
		// CDN off by default; its tunables still carry their defaults.
		CDNChannels:    []string{"live"},
		CDNRedirect:    true,
		CDNConcurrency: 2,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load() = %+v\nwant %+v", cfg, want)
	}
}

// TestLoadRequiresTheReadOnlyDatabaseAndBlobRoot keeps the read-only boundary honest:
// Patch cannot serve without the patch_ro URL and the volume Config writes blobs to,
// and neither has a default that could point at the wrong thing.
func TestLoadRequiresTheReadOnlyDatabaseAndBlobRoot(t *testing.T) {
	setAll(t)

	_, err := Load()
	if err == nil {
		t.Fatal("Load() accepted an environment with no database, blob root or jwks")
	}
	for _, want := range []string{
		"PATCH_DATABASE_URL is required",
		"PATCH_BLOB_ROOT is required",
		"PATCH_STAFF_JWKS_URL is required",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// TestLoadRequiresRecordingsAsAPair: half a recording configuration is a deployment
// mistake, not a half-working feature. A database with no volume (or the reverse) would
// register routes that can only fail, so Load refuses it at start-up.
func TestLoadRequiresRecordingsAsAPair(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(*testing.T)
		wants []string
	}{
		{
			name: "database without a volume",
			set: func(t *testing.T) {
				t.Setenv("PATCH_RECORDINGS_DATABASE_URL", "postgres://patch_rw@postgres/patch")
			},
			wants: []string{"PATCH_RECORDINGS_DATABASE_URL and PATCH_RECORDING_ROOT must be set together"},
		},
		{
			name: "volume without a database",
			set: func(t *testing.T) {
				t.Setenv("PATCH_RECORDING_ROOT", "/var/lib/otomo/recordings")
			},
			wants: []string{"PATCH_RECORDINGS_DATABASE_URL and PATCH_RECORDING_ROOT must be set together"},
		},
		{
			name: "both, but no player domain",
			set: func(t *testing.T) {
				t.Setenv("PATCH_RECORDINGS_DATABASE_URL", "postgres://patch_rw@postgres/patch")
				t.Setenv("PATCH_RECORDING_ROOT", "/var/lib/otomo/recordings")
			},
			wants: []string{"PATCH_PLAYER_JWKS_FILE"},
		},
		{
			name: "a player file that is not absolute",
			set: func(t *testing.T) {
				t.Setenv("PATCH_RECORDINGS_DATABASE_URL", "postgres://patch_rw@postgres/patch")
				t.Setenv("PATCH_RECORDING_ROOT", "/var/lib/otomo/recordings")
				t.Setenv("PATCH_PLAYER_JWKS_FILE", "player_jwks.json")
				t.Setenv("PATCH_PLAYER_ISSUER", "https://auth.otomo.internal")
				t.Setenv("PATCH_PLAYER_AUDIENCE", "otomo:player")
			},
			wants: []string{"PATCH_PLAYER_JWKS_FILE", "not an absolute path"},
		},
		{
			name: "the player and staff issuers are the same",
			set: func(t *testing.T) {
				t.Setenv("PATCH_RECORDINGS_DATABASE_URL", "postgres://patch_rw@postgres/patch")
				t.Setenv("PATCH_RECORDING_ROOT", "/var/lib/otomo/recordings")
				t.Setenv("PATCH_PLAYER_JWKS_FILE", "/run/secrets/jwks/player_jwks.json")
				t.Setenv("PATCH_PLAYER_ISSUER", "https://admin-auth.otomo.internal")
				t.Setenv("PATCH_PLAYER_AUDIENCE", "otomo:player")
			},
			wants: []string{"player and staff tokens must be distinguishable"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveEnv(t)
			tc.set(t)

			_, err := Load()
			if err == nil {
				t.Fatal("Load() accepted a half-configured recording environment")
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
		})
	}
}

// TestLoadRecordingsDatabaseReadsOnlyTheDSN: migrate runs on a fresh host, before the
// volume exists or any key has been generated, so it must not demand any of them.
func TestLoadRecordingsDatabaseReadsOnlyTheDSN(t *testing.T) {
	setAll(t)
	t.Setenv("PATCH_RECORDINGS_DATABASE_URL", "postgres://patch_rw@postgres/patch")

	cfg, err := LoadRecordingsDatabase()
	if err != nil {
		t.Fatalf("LoadRecordingsDatabase() = %v", err)
	}
	if cfg.RecordingsDatabaseURL != "postgres://patch_rw@postgres/patch" {
		t.Errorf("RecordingsDatabaseURL = %q", cfg.RecordingsDatabaseURL)
	}

	setAll(t)
	if _, err := LoadRecordingsDatabase(); err == nil {
		t.Error("LoadRecordingsDatabase() accepted an environment with no recordings database")
	}
}

// TestLoadReportsEveryProblemAtOnce is the property that makes a failed start-up
// useful: a container that reports one problem per restart makes an operator iterate
// through their environment file one line at a time.
func TestLoadReportsEveryProblemAtOnce(t *testing.T) {
	serveEnv(t)
	t.Setenv("PATCH_STAFF_JWKS_URL", "not-a-url")
	t.Setenv("PATCH_DB_MAX_CONNS", "lots")
	t.Setenv("PATCH_READ_TIMEOUT", "10 seconds")
	t.Setenv("PATCH_SHUTDOWN_TIMEOUT", "-5s")
	t.Setenv("PATCH_JWT_CLOCK_SKEW", "-1s")
	t.Setenv("PATCH_POLL_INTERVAL", "0s")
	t.Setenv("PATCH_LOG_LEVEL", "verbose")

	_, err := Load()
	if err == nil {
		t.Fatal("Load accepted an environment full of bad values")
	}
	for _, want := range []string{
		"PATCH_DB_MAX_CONNS",
		"PATCH_READ_TIMEOUT",
		"PATCH_SHUTDOWN_TIMEOUT",
		"PATCH_JWT_CLOCK_SKEW",
		"PATCH_POLL_INTERVAL",
		"PATCH_LOG_LEVEL",
		"PATCH_STAFF_JWKS_URL",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

func TestLoadRejectsRelativeJwksURL(t *testing.T) {
	tests := []string{
		"/.well-known/jwks.json",
		"php-admin/.well-known/jwks.json",
		"://php-admin",
	}
	for _, raw := range tests {
		t.Run(raw, func(t *testing.T) {
			serveEnv(t)
			t.Setenv("PATCH_STAFF_JWKS_URL", raw)

			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "absolute URL") {
				t.Fatalf("Load() error = %v, want an absolute-URL complaint", err)
			}
		})
	}
}

func TestLoadAcceptsEveryValidValue(t *testing.T) {
	serveEnv(t)
	t.Setenv("PATCH_LISTEN_ADDR", "127.0.0.1:0")
	t.Setenv("PATCH_METRICS_ADDR", "127.0.0.1:0")
	t.Setenv("PATCH_DB_MAX_CONNS", "3")
	t.Setenv("PATCH_STAFF_JWKS_REFRESH", "5m")
	t.Setenv("PATCH_JWT_CLOCK_SKEW", "0s")
	t.Setenv("PATCH_POLL_INTERVAL", "15s")
	t.Setenv("PATCH_LOG_LEVEL", "debug")

	// A zero clock skew is the one value that must survive a "positive" check: it is
	// a legitimate choice for a deployment whose containers share a clock source.
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:0" || cfg.DBMaxConns != 3 || cfg.BlobRoot != "/var/lib/otomo/blobs" {
		t.Errorf("Load() = %+v", cfg)
	}
	if cfg.JWKSRefresh != 5*time.Minute || cfg.PollInterval != 15*time.Second {
		t.Errorf("JWKSRefresh = %s, PollInterval = %s; want 5m and 15s", cfg.JWKSRefresh, cfg.PollInterval)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %s, want debug", cfg.LogLevel)
	}
}

// TestLoadTreatsEmptyAsUnset is what stops an empty variable in a compose file from
// blanking out a default and leaving the service with no listener address.
func TestLoadTreatsEmptyAsUnset(t *testing.T) {
	serveEnv(t)
	t.Setenv("PATCH_LISTEN_ADDR", "")
	t.Setenv("PATCH_DB_MAX_CONNS", "")
	t.Setenv("PATCH_STAFF_ISSUER", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if cfg.ListenAddr != ":8080" {
		t.Errorf("ListenAddr = %q, want the default :8080", cfg.ListenAddr)
	}
	if cfg.DBMaxConns != 4 {
		t.Errorf("DBMaxConns = %d, want the default 4", cfg.DBMaxConns)
	}
	if cfg.StaffIssuer != "https://admin-auth.otomo.internal" {
		t.Errorf("StaffIssuer = %q, want the default", cfg.StaffIssuer)
	}
}

// recordingsEnv is serveEnv plus the pair that turns recordings on.
func recordingsEnv(t *testing.T) {
	t.Helper()
	serveEnv(t)
	t.Setenv("PATCH_RECORDINGS_DATABASE_URL", "postgres://patch_rw@postgres/patch")
	t.Setenv("PATCH_RECORDING_ROOT", "/var/lib/otomo/recordings")
	t.Setenv("PATCH_PLAYER_JWKS_FILE", filepath.Join(t.TempDir(), "jwks.json"))
	t.Setenv("PATCH_PLAYER_ISSUER", "https://auth.otomo.internal")
	t.Setenv("PATCH_PLAYER_AUDIENCE", "otomo:player")
}

func TestRetentionAcceptsDaysDurationsAndZero(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"":     30 * 24 * time.Hour,
		"7d":   7 * 24 * time.Hour,
		"36h":  36 * time.Hour,
		"0":    0,
		" 2d ": 2 * 24 * time.Hour,
	} {
		serveEnv(t)
		t.Setenv("PATCH_RECORDING_RETENTION", raw)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		if cfg.RecordingRetention != want {
			t.Errorf("%q: retention = %v, want %v", raw, cfg.RecordingRetention, want)
		}
	}
	for _, bad := range []string{"-1d", "abc", "0d", "99999d", "-5h", "30m", "1h", "23h", "90s"} {
		serveEnv(t)
		t.Setenv("PATCH_RECORDING_RETENTION", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PATCH_RECORDING_RETENTION") {
			t.Errorf("%q: err = %v, want a PATCH_RECORDING_RETENTION problem", bad, err)
		}
	}
}

func TestPlayerUploadNeedsAllFourHostCheckSettings(t *testing.T) {
	recordingsEnv(t)
	if cfg, err := Load(); err != nil || cfg.PlayerUploadEnabled() {
		t.Fatalf("without host-check settings: enabled=%v err=%v, want off and valid", cfg.PlayerUploadEnabled(), err)
	}

	recordingsEnv(t)
	t.Setenv("PATCH_ALLOCATOR_URL", "http://allocator:8080")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Errorf("one of four: err = %v", err)
	}

	recordingsEnv(t)
	t.Setenv("PATCH_ALLOCATOR_URL", "http://allocator:8080")
	t.Setenv("PATCH_ALLOCATOR_KEY_FILE", "/run/a.key")
	t.Setenv("PATCH_MATCHMAKER_URL", "http://matchmaker:8081")
	t.Setenv("PATCH_MATCHMAKER_KEY_FILE", "/run/m.key")
	cfg, err := Load()
	if err != nil || !cfg.PlayerUploadEnabled() {
		t.Fatalf("all four: enabled=%v err=%v", cfg.PlayerUploadEnabled(), err)
	}
	if cfg.PlayerRecordingMaxBytes != 8<<20 {
		t.Errorf("player cap = %d, want the 8 MiB default", cfg.PlayerRecordingMaxBytes)
	}

	t.Setenv("PATCH_PLAYER_RECORDING_MAX_BYTES", "999999999")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "must not exceed") {
		t.Errorf("player cap above the server cap: err = %v", err)
	}
}

func TestPlayerUploadWithoutRecordingsIsRefused(t *testing.T) {
	serveEnv(t)
	t.Setenv("PATCH_ALLOCATOR_URL", "http://allocator:8080")
	t.Setenv("PATCH_ALLOCATOR_KEY_FILE", "/run/a.key")
	t.Setenv("PATCH_MATCHMAKER_URL", "http://matchmaker:8081")
	t.Setenv("PATCH_MATCHMAKER_KEY_FILE", "/run/m.key")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "player replay uploads need") {
		t.Errorf("err = %v", err)
	}
}

func TestPlayerRecordingKindsAreValidated(t *testing.T) {
	recordingsEnv(t)
	t.Setenv("PATCH_ALLOCATOR_URL", "http://allocator:8080")
	t.Setenv("PATCH_ALLOCATOR_KEY_FILE", "/run/a.key")
	t.Setenv("PATCH_MATCHMAKER_URL", "http://matchmaker:8081")
	t.Setenv("PATCH_MATCHMAKER_KEY_FILE", "/run/m.key")
	t.Setenv("PATCH_PLAYER_RECORDING_KINDS", "replay.v1, replay.v2")
	cfg, err := Load()
	if err != nil || len(cfg.PlayerRecordingKinds) != 2 || cfg.PlayerRecordingKinds[1] != "replay.v2" {
		t.Fatalf("kinds = %v err = %v", cfg.PlayerRecordingKinds, err)
	}
	t.Setenv("PATCH_PLAYER_RECORDING_KINDS", "Replay/../x")
	if _, err := Load(); err == nil {
		t.Error("an invalid kind was accepted")
	}
}

// Retention deletes on a schedule, so the floor is a hard refusal and the server-origin setting
// is off unless somebody opts in.
func TestServerRetentionDefaultsOffAndHasTheSameFloor(t *testing.T) {
	serveEnv(t)
	cfg, err := Load()
	if err != nil || cfg.RecordingRetentionServer != 0 {
		t.Fatalf("default = %v err=%v, want 0 (keep)", cfg.RecordingRetentionServer, err)
	}
	t.Setenv("PATCH_RECORDING_RETENTION_SERVER", "90d")
	if cfg, err := Load(); err != nil || cfg.RecordingRetentionServer != 90*24*time.Hour {
		t.Errorf("90d: %v %v", cfg.RecordingRetentionServer, err)
	}
	t.Setenv("PATCH_RECORDING_RETENTION_SERVER", "5m")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PATCH_RECORDING_RETENTION_SERVER") {
		t.Errorf("5m accepted: %v", err)
	}
}
