package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func serveEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"TELEMETRY_DATABASE_URL":     "postgres://telemetry_rw:x@postgres:5432/telemetry",
		"TELEMETRY_VALKEY_URL":       "valkey://default:x@valkey:6379/4",
		"TELEMETRY_HMAC_KEY_FILE":    "/run/secrets/telemetry/hmac.key",
		"TELEMETRY_PLAYER_JWKS_FILE": "/run/secrets/jwks/player_jwks.json",
		"TELEMETRY_PLAYER_ISSUER":    "https://auth.otomo.internal",
		"TELEMETRY_PLAYER_AUDIENCE":  "otomo:player",
		"TELEMETRY_STAFF_JWKS_URL":   "http://admin-auth:8080/.well-known/jwks.json",
		"TELEMETRY_STAFF_ISSUER":     "https://admin-auth.otomo.internal",
		"TELEMETRY_STAFF_AUDIENCE":   "otomo:staff",
	} {
		t.Setenv(k, v)
	}
}

func TestServeDefaults(t *testing.T) {
	serveEnv(t)
	c, err := Load(ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	if c.BatchMaxBytes != 64<<10 || c.BatchMaxEvents != 50 || c.CrashReportMax != 64<<10 || c.CrashLogMax != 256<<10 || c.GroupEventCap != 50 {
		t.Errorf("limits: %+v", c)
	}
	if c.SessionRetention != 90*24*time.Hour || c.CrashEventRetention != 60*24*time.Hour || c.LogMaxBytes != 512<<20 {
		t.Errorf("retention: %v %v %d", c.SessionRetention, c.CrashEventRetention, c.LogMaxBytes)
	}
	if c.CrashBodyMax != c.CrashReportMax+c.CrashLogMax+64<<10 {
		t.Errorf("body cap %d", c.CrashBodyMax)
	}
	if c.ListenAddr != ":8080" || c.MetricsAddr != ":9090" {
		t.Errorf("addrs %q %q", c.ListenAddr, c.MetricsAddr)
	}
}

func TestMigrateNeedsOnlyTheDatabase(t *testing.T) {
	t.Setenv("TELEMETRY_DATABASE_URL", "postgres://x")
	if _, err := Load(ModeMigrate); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TELEMETRY_DATABASE_URL", "")
	if _, err := Load(ModeMigrate); err == nil {
		t.Fatal("a missing database URL was accepted")
	}
}

func TestServeReportsEveryProblemAtOnce(t *testing.T) {
	for _, k := range []string{"DATABASE_URL", "VALKEY_URL", "HMAC_KEY_FILE", "PLAYER_JWKS_FILE", "PLAYER_ISSUER", "STAFF_JWKS_URL"} {
		t.Setenv("TELEMETRY_"+k, "")
	}
	_, err := Load(ModeServe)
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"TELEMETRY_DATABASE_URL", "TELEMETRY_VALKEY_URL", "TELEMETRY_HMAC_KEY_FILE", "TELEMETRY_PLAYER_JWKS_FILE", "TELEMETRY_PLAYER_ISSUER", "TELEMETRY_STAFF_JWKS_FILE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not name %s: %v", want, err)
		}
	}
}

func TestBothJWKSSourcesAreRefused(t *testing.T) {
	serveEnv(t)
	t.Setenv("TELEMETRY_PLAYER_JWKS_URL", "http://auth:8080/jwks")
	if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("%v", err)
	}
}

// Every limit that protects the service refuses zero, negatives and absurd values: "unlimited" is not a setting.
func TestLimitsCannotBeDisabled(t *testing.T) {
	serveEnv(t)
	for k, v := range map[string]string{
		"TELEMETRY_BATCH_MAX_BYTES": "0", "TELEMETRY_BATCH_MAX_EVENTS": "-1", "TELEMETRY_CRASH_LOG_MAX_BYTES": "99999999999",
		"TELEMETRY_CRASHES_PER_DAY": "0", "TELEMETRY_BATCHES_PER_MIN": "abc", "TELEMETRY_EVENTS_PER_DAY": "0",
		"TELEMETRY_LOG_MAX_MB": "0", "TELEMETRY_MAX_CONCURRENT_UPLOADS": "0", "TELEMETRY_MAX_CONCURRENT_BATCHES": "0", "TELEMETRY_BODY_READ_TIMEOUT": "0s", "TELEMETRY_GLOBAL_CRASHES_PER_DAY": "0", "TELEMETRY_REGRESSION_MIN_PLAYERS": "0", "TELEMETRY_PLAYER_GROUP_EVENT_CAP": "0", "TELEMETRY_GROUP_EVENT_CAP": "0", "TELEMETRY_SESSION_RETENTION_DAYS": "0",
		"TELEMETRY_SWEEP_INTERVAL": "0s", "TELEMETRY_DB_MAX_CONNS": "0",
	} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), k) {
				t.Fatalf("%s=%s: %v", k, v, err)
			}
		})
	}
}

func TestHMACKey(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "k")
		_ = os.WriteFile(p, []byte(s), 0o600)
		return p
	}
	if k, err := HMACKey(write("  " + strings.Repeat("a", 64) + "\n")); err != nil || len(k) != 64 {
		t.Errorf("%d %v", len(k), err)
	}
	if _, err := HMACKey(write("short")); err == nil {
		t.Error("a short key was accepted")
	}
	if _, err := HMACKey(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing file was accepted")
	}
}

func TestListenersMustDiffer(t *testing.T) {
	serveEnv(t)
	t.Setenv("TELEMETRY_LISTEN_ADDR", ":9090")
	if _, err := Load(ModeServe); err == nil {
		t.Fatal("accepted")
	}
}
