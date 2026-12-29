package config_test

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/config"
)

var envVars = []string{
	"AUTH_LISTEN_ADDR",
	"AUTH_METRICS_ADDR",
	"AUTH_DATABASE_URL",
	"AUTH_DB_MAX_CONNS",
	"AUTH_SIGNING_KEY_PATH",
	"AUTH_ISSUER",
	"AUTH_AUDIENCE",
	"AUTH_ACCESS_TOKEN_TTL",
	"AUTH_REFRESH_TOKEN_TTL",
	"AUTH_PUBLIC_SESSION_URL",
	"AUTH_READ_TIMEOUT",
	"AUTH_WRITE_TIMEOUT",
	"AUTH_IDLE_TIMEOUT",
	"AUTH_SHUTDOWN_TIMEOUT",
	"AUTH_LOG_LEVEL",
	"AUTH_DEVICE_PEPPER_FILE",
	"AUTH_DEVICE_LEGACY_LOOKUP",
	"AUTH_JWKS_EXPORT_PATH",
	"AUTH_REFRESH_REUSE_GRACE",
	"AUTH_CREATE_QUOTA_PER_IP_HOUR",
	"AUTH_TRUSTED_PROXIES",
	"AUTH_REFRESH_RETENTION",
	"AUTH_LOGIN_EVENT_RETENTION",
	"AUTH_RETENTION_REFRESH_TOKENS",
	"AUTH_RETENTION_LOGIN_EVENTS",
	"AUTH_RETENTION_CREATE_BUDGET",
	"AUTH_REAPER_INTERVAL",
	"AUTH_APPLE_CLIENT_IDS",
	"AUTH_APPLE_JWKS_URL",
	"AUTH_APPLE_REQUIRE_NONCE",
	"AUTH_APPLE_TIMEOUT",
	"AUTH_ENV",
	"AUTH_PROTOTYPE_ENABLED",
}

// 01-auth §11.7: AUTH_ENV is production unless set, and only dev, staging and
// production are accepted, so a typo cannot pass for dev. The prototype is off by default.
func TestAuthEnvDefaultsToProductionAndRefusesUnknownValues(t *testing.T) {
	cfg, err := loadGenkey(t, nil)
	if err != nil || cfg.Env != "production" || cfg.PrototypeEnabled {
		t.Errorf("defaults = %q, prototype %v, %v; want production, off", cfg.Env, cfg.PrototypeEnabled, err)
	}
	for _, env := range []string{"dev", "staging", "production"} {
		if cfg, err := loadGenkey(t, map[string]string{"AUTH_ENV": env}); err != nil || cfg.Env != env {
			t.Errorf("AUTH_ENV=%s: %q, %v", env, cfg.Env, err)
		}
	}
	for _, env := range []string{"development", "Dev", "test"} {
		if _, err := loadGenkey(t, map[string]string{"AUTH_ENV": env}); err == nil || !strings.Contains(err.Error(), "AUTH_ENV") {
			t.Errorf("AUTH_ENV=%s was accepted: %v", env, err)
		}
	}
}

// §11.7 step 2 and §13 item 22: serve accepts AUTH_PROTOTYPE_ENABLED=true only with
// AUTH_ENV=dev, and refuses it with any other environment, naming both variables.
func TestServeRefusesThePrototypeOutsideDev(t *testing.T) {
	serve := func(env map[string]string) (config.Config, error) {
		clearEnv(t)
		t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")
		t.Setenv("AUTH_SIGNING_KEY_PATH", "/run/secrets/key.pem")
		t.Setenv("AUTH_DEVICE_PEPPER_FILE", "/run/secrets/device_pepper")
		for k, v := range env {
			t.Setenv(k, v)
		}
		return config.Load(config.ModeServe)
	}
	if cfg, err := serve(map[string]string{"AUTH_PROTOTYPE_ENABLED": "true", "AUTH_ENV": "dev"}); err != nil || !cfg.PrototypeEnabled {
		t.Errorf("prototype in dev: %v, %v; want enabled", cfg.PrototypeEnabled, err)
	}
	for _, env := range map[string]map[string]string{
		"production by default": {"AUTH_PROTOTYPE_ENABLED": "true"},
		"production":            {"AUTH_PROTOTYPE_ENABLED": "true", "AUTH_ENV": "production"},
		"staging":               {"AUTH_PROTOTYPE_ENABLED": "true", "AUTH_ENV": "staging"},
	} {
		_, err := serve(env)
		if err == nil || !strings.Contains(err.Error(), "AUTH_PROTOTYPE_ENABLED") || !strings.Contains(err.Error(), "AUTH_ENV") {
			t.Errorf("prototype with %v was accepted or not explained: %v", env, err)
		}
	}
	if _, err := serve(map[string]string{"AUTH_PROTOTYPE_ENABLED": "maybe", "AUTH_ENV": "dev"}); err == nil {
		t.Error("a garbage AUTH_PROTOTYPE_ENABLED was accepted")
	}
}

// R30 and §9: the reaper keeps spent and revoked refresh rows 7 days and audit rows 90,
// and sweeps hourly, unless set. A zero or negative value is refused: a zero retention
// would delete the evidence reuse detection needs.
func TestReaperSettingsDefaultToTheSpec(t *testing.T) {
	cfg, err := loadGenkey(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RefreshRetention != 168*time.Hour || cfg.LoginEventRetention != 2160*time.Hour || cfg.ReaperInterval != time.Hour {
		t.Errorf("reaper defaults = %v, %v, %v; want 168h, 2160h, 1h", cfg.RefreshRetention, cfg.LoginEventRetention, cfg.ReaperInterval)
	}
	if cfg.CreateBudgetRetention != 2*time.Hour {
		t.Errorf("create budget retention = %v, want 2h", cfg.CreateBudgetRetention)
	}
	if _, err := loadGenkey(t, map[string]string{"AUTH_REAPER_INTERVAL": "0"}); err == nil || !strings.Contains(err.Error(), "AUTH_REAPER_INTERVAL") {
		t.Errorf("AUTH_REAPER_INTERVAL=0 was accepted: %v", err)
	}
	for _, key := range []string{"AUTH_REFRESH_RETENTION", "AUTH_LOGIN_EVENT_RETENTION", "AUTH_RETENTION_REFRESH_TOKENS", "AUTH_RETENTION_LOGIN_EVENTS"} {
		if _, err := loadGenkey(t, map[string]string{key: "-1h"}); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=-1h was accepted: %v", key, err)
		}
	}
}

// design/41: the retention periods have AUTH_RETENTION_* names; 0 keeps the rows, the older
// names are still read, and the two names of one period set to different values is refused.
func TestRetentionNamesZeroKeepsAndOldNamesStillWork(t *testing.T) {
	cfg, err := loadGenkey(t, map[string]string{"AUTH_RETENTION_LOGIN_EVENTS": "0", "AUTH_REFRESH_RETENTION": "24h"})
	if err != nil || cfg.LoginEventRetention != 0 || cfg.RefreshRetention != 24*time.Hour {
		t.Errorf("= %v, %v, %v; want 0 (keep) and 24h from the old name", cfg.LoginEventRetention, cfg.RefreshRetention, err)
	}
	if _, err := loadGenkey(t, map[string]string{"AUTH_RETENTION_LOGIN_EVENTS": "24h", "AUTH_LOGIN_EVENT_RETENTION": "48h"}); err == nil {
		t.Error("two names of one period with different values were accepted")
	}
	if _, err := loadGenkey(t, map[string]string{"AUTH_RETENTION_CREATE_BUDGET": "1h"}); err == nil || !strings.Contains(err.Error(), "AUTH_RETENTION_CREATE_BUDGET") {
		t.Errorf("a create budget retention under 2h was accepted: %v", err)
	}
}

// The reap command needs only the database.
func TestLoadReapNeedsOnlyTheDatabase(t *testing.T) {
	clearEnv(t)
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")
	if _, err := config.Load(config.ModeReap); err != nil {
		t.Errorf("Load(ModeReap): %v", err)
	}
}

// R24 and R26: five creates per address per hour unless set; 0 turns the quota off; a
// negative or unparseable value is refused.
func TestCreateQuotaDefaultsToFiveAndZeroTurnsItOff(t *testing.T) {
	cfg, err := loadGenkey(t, nil)
	if err != nil || cfg.CreateQuotaPerIPHour != 5 {
		t.Errorf("default quota = %d, %v; want 5", cfg.CreateQuotaPerIPHour, err)
	}
	cfg, err = loadGenkey(t, map[string]string{"AUTH_CREATE_QUOTA_PER_IP_HOUR": "0"})
	if err != nil || cfg.CreateQuotaPerIPHour != 0 {
		t.Errorf("AUTH_CREATE_QUOTA_PER_IP_HOUR=0: %d, %v; want 0", cfg.CreateQuotaPerIPHour, err)
	}
	for _, raw := range []string{"-1", "five", "1.5"} {
		if _, err := loadGenkey(t, map[string]string{"AUTH_CREATE_QUOTA_PER_IP_HOUR": raw}); err == nil ||
			!strings.Contains(err.Error(), "AUTH_CREATE_QUOTA_PER_IP_HOUR") {
			t.Errorf("AUTH_CREATE_QUOTA_PER_IP_HOUR=%s was accepted: %v", raw, err)
		}
	}
}

// R25: AUTH_TRUSTED_PROXIES is a comma-separated list of CIDRs or bare addresses; empty
// trusts nobody, and anything unparseable is refused rather than trusted.
func TestTrustedProxiesParseCIDRsAndBareAddresses(t *testing.T) {
	cfg, err := loadGenkey(t, nil)
	if err != nil || len(cfg.TrustedProxies) != 0 {
		t.Errorf("default trusted proxies = %v, %v; want none", cfg.TrustedProxies, err)
	}
	cfg, err = loadGenkey(t, map[string]string{"AUTH_TRUSTED_PROXIES": "172.31.251.2, 10.0.0.0/8,2001:db8::1"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range cfg.TrustedProxies {
		got = append(got, p.String())
	}
	if strings.Join(got, " ") != "172.31.251.2/32 10.0.0.0/8 2001:db8::1/128" {
		t.Errorf("trusted proxies = %v", got)
	}
	for _, raw := range []string{"gateway", "10.0.0.0/33", "1.2.3.4.5"} {
		if _, err := loadGenkey(t, map[string]string{"AUTH_TRUSTED_PROXIES": raw}); err == nil ||
			!strings.Contains(err.Error(), "AUTH_TRUSTED_PROXIES") {
			t.Errorf("AUTH_TRUSTED_PROXIES=%q was accepted: %v", raw, err)
		}
	}
}

// loadGenkey loads a genkey configuration (the mode with the fewest requirements) with
// extra variables set, for tests that are about one setting.
func loadGenkey(t *testing.T, env map[string]string) (config.Config, error) {
	t.Helper()
	clearEnv(t)
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")
	for k, v := range env {
		t.Setenv(k, v)
	}
	return config.Load(config.ModeGenkey)
}

// R14 and §9: the refresh reuse grace is 30 s unless set.
func TestRefreshReuseGraceDefaultsToThirtySeconds(t *testing.T) {
	cfg, err := loadGenkey(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RefreshReuseGrace != 30*time.Second {
		t.Errorf("RefreshReuseGrace = %v, want 30s", cfg.RefreshReuseGrace)
	}
}

// R15: 0 is the rollback switch, so unlike the other durations it is allowed.
func TestARefreshReuseGraceOfZeroTurnsTheWindowOff(t *testing.T) {
	for _, raw := range []string{"0", "0s"} {
		cfg, err := loadGenkey(t, map[string]string{"AUTH_REFRESH_REUSE_GRACE": raw})
		if err != nil || cfg.RefreshReuseGrace != 0 {
			t.Errorf("AUTH_REFRESH_REUSE_GRACE=%s: %v, %v; want 0", raw, cfg.RefreshReuseGrace, err)
		}
	}
}

// §9: a window longer than 5 minutes is refused at startup, as are a negative and an
// unparseable one. 5m itself is allowed.
func TestARefreshReuseGraceAboveFiveMinutesIsRefused(t *testing.T) {
	if cfg, err := loadGenkey(t, map[string]string{"AUTH_REFRESH_REUSE_GRACE": "5m"}); err != nil || cfg.RefreshReuseGrace != 5*time.Minute {
		t.Errorf("AUTH_REFRESH_REUSE_GRACE=5m: %v, %v; want accepted", cfg.RefreshReuseGrace, err)
	}
	for _, raw := range []string{"5m1s", "1h", "-1s", "soon"} {
		_, err := loadGenkey(t, map[string]string{"AUTH_REFRESH_REUSE_GRACE": raw})
		if err == nil || !strings.Contains(err.Error(), "AUTH_REFRESH_REUSE_GRACE") {
			t.Errorf("AUTH_REFRESH_REUSE_GRACE=%s was accepted: %v", raw, err)
		}
	}
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, key := range envVars {
		t.Setenv(key, "")
	}
}

func TestLoadEmptyEnvNamesEveryRequiredVar(t *testing.T) {
	clearEnv(t)

	_, err := config.Load(config.ModeServe)
	if err == nil {
		t.Fatal("Load with an empty environment returned no error")
	}
	for _, want := range []string{"AUTH_DATABASE_URL", "AUTH_SIGNING_KEY_PATH", "AUTH_DEVICE_PEPPER_FILE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

func TestLoadReportsEveryProblemAtOnce(t *testing.T) {
	clearEnv(t)
	t.Setenv("AUTH_ACCESS_TOKEN_TTL", "soon")
	t.Setenv("AUTH_DB_MAX_CONNS", "lots")
	t.Setenv("AUTH_LOG_LEVEL", "verbose")

	_, err := config.Load(config.ModeServe)
	if err == nil {
		t.Fatal("Load with invalid values returned no error")
	}
	for _, want := range []string{"AUTH_ACCESS_TOKEN_TTL", "AUTH_DB_MAX_CONNS", "AUTH_LOG_LEVEL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

// TestServeNoLongerNeedsAPublicSessionURL: the services hand-off was dropped (D2), so
// serve starts without AUTH_PUBLIC_SESSION_URL, and a value left over in an old
// environment is ignored rather than validated.
func TestServeNoLongerNeedsAPublicSessionURL(t *testing.T) {
	for _, leftover := range []string{"", "not a url"} {
		clearEnv(t)
		t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")
		t.Setenv("AUTH_SIGNING_KEY_PATH", "/run/secrets/auth_signing_key.pem")
		t.Setenv("AUTH_DEVICE_PEPPER_FILE", "/run/secrets/device_pepper")
		t.Setenv("AUTH_PUBLIC_SESSION_URL", leftover)
		if _, err := config.Load(config.ModeServe); err != nil {
			t.Errorf("Load(serve) with AUTH_PUBLIC_SESSION_URL=%q: %v", leftover, err)
		}
	}
}

func TestLoadServeDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")
	t.Setenv("AUTH_SIGNING_KEY_PATH", "/run/secrets/auth_signing_key.pem")
	t.Setenv("AUTH_DEVICE_PEPPER_FILE", "/run/secrets/device_pepper")

	cfg, err := config.Load(config.ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"ListenAddr", cfg.ListenAddr, ":8080"},
		{"MetricsAddr", cfg.MetricsAddr, ":9090"},
		{"DBMaxConns", cfg.DBMaxConns, int32(8)},
		{"Issuer", cfg.Issuer, "https://auth.otomo.internal"},
		{"Audience", cfg.Audience, "otomo:player"},
		{"AccessTokenTTL", cfg.AccessTokenTTL, 15 * time.Minute},
		{"RefreshTokenTTL", cfg.RefreshTokenTTL, 720 * time.Hour},
		{"ReadTimeout", cfg.ReadTimeout, 10 * time.Second},
		{"WriteTimeout", cfg.WriteTimeout, 30 * time.Second},
		{"IdleTimeout", cfg.IdleTimeout, 120 * time.Second},
		{"ShutdownTimeout", cfg.ShutdownTimeout, 15 * time.Second},
		{"LogLevel", cfg.LogLevel, slog.LevelInfo},
		{"DevicePepperFile", cfg.DevicePepperFile, "/run/secrets/device_pepper"},
		{"DeviceLegacyLookup", cfg.DeviceLegacyLookup, true},
		{"JWKSExportPath", cfg.JWKSExportPath, ""},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestLoadGenkeyDoesNotRequireSigningKeyPath(t *testing.T) {
	clearEnv(t)
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")

	cfg, err := config.Load(config.ModeGenkey)
	if err != nil {
		t.Fatalf("Load(ModeGenkey): %v", err)
	}
	if cfg.SigningKeyPath != "" {
		t.Errorf("SigningKeyPath = %q, want empty", cfg.SigningKeyPath)
	}
}

func TestLoadGenkeyDoesNotRequireThePepperFile(t *testing.T) {
	clearEnv(t)
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")
	if _, err := config.Load(config.ModeGenkey); err != nil {
		t.Fatalf("Load(ModeGenkey) without a pepper file: %v", err)
	}
}

func TestDeviceLegacyLookupParsesAndRefusesGarbage(t *testing.T) {
	for raw, want := range map[string]bool{"false": false, "true": true, "0": false} {
		clearEnv(t)
		t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")
		t.Setenv("AUTH_DEVICE_LEGACY_LOOKUP", raw)
		cfg, err := config.Load(config.ModeGenkey)
		if err != nil || cfg.DeviceLegacyLookup != want {
			t.Errorf("AUTH_DEVICE_LEGACY_LOOKUP=%s: %v, %v; want %v", raw, cfg.DeviceLegacyLookup, err, want)
		}
	}
	clearEnv(t)
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")
	t.Setenv("AUTH_DEVICE_LEGACY_LOOKUP", "yes please")
	if _, err := config.Load(config.ModeGenkey); err == nil || !strings.Contains(err.Error(), "AUTH_DEVICE_LEGACY_LOOKUP") {
		t.Errorf("a garbage AUTH_DEVICE_LEGACY_LOOKUP was accepted: %v", err)
	}
}
