package config

import (
	"strings"
	"testing"
	"time"
)

func setServeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("MATCHMAKER_DATABASE_URL", "postgres://u:***@db:5432/matchmaker")
	t.Setenv("MATCHMAKER_VALKEY_URL", "valkey://default:p@valkey:6379/2")
	t.Setenv("MATCHMAKER_CALLBACK_KEY_PATH", "/run/secrets/service_keys/matchmaker_allocator.key")
	t.Setenv("MATCHMAKER_GAMESERVER_KEY_PATH", "/run/secrets/service_keys/matchmaker_gameserver.key")
	t.Setenv("MATCHMAKER_CHAT_KEY_PATH", "/run/secrets/service_keys/matchmaker_chat.key")
	t.Setenv("MATCHMAKER_ECONOMY_URL", "http://economy:8081")
	t.Setenv("MATCHMAKER_ECONOMY_KEY_FILE", "/run/secrets/service_keys/economy_matchmaker.key")
	t.Setenv("MATCHMAKER_ALLOCATOR_URL", "http://allocator:8080")
	t.Setenv("MATCHMAKER_ALLOCATOR_KEY_FILE", "/run/secrets/service_keys/allocator_matchmaker.key")
	t.Setenv("MATCHMAKER_SESSION_URL", "http://session:8081")
	t.Setenv("MATCHMAKER_SESSION_KEY_FILE", "/run/secrets/service_keys/session_matchmaker.key")
	t.Setenv("MATCHMAKER_PLAYER_JWKS_FILE", "/run/secrets/jwks/player_jwks.json")
	t.Setenv("MATCHMAKER_PLAYER_ISSUER", "https://auth.otomo.internal")
	t.Setenv("MATCHMAKER_PLAYER_AUDIENCE", "otomo:player")
	t.Setenv("MATCHMAKER_PATCH_URL", "http://patch:8081")
	t.Setenv("MATCHMAKER_PATCH_KEY_FILE", "/run/secrets/service_keys/patch_matchmaker.key")
}

func TestLoadServeDefaults(t *testing.T) {
	setServeEnv(t)
	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":8080" || cfg.InternalAddr != ":8081" || cfg.MetricsAddr != ":9090" || cfg.DBMaxConns != 8 {
		t.Fatalf("defaults = %+v", cfg)
	}
	if cfg.CallbackKeyPath != "/run/secrets/service_keys/matchmaker_allocator.key" {
		t.Fatalf("callback key path = %q", cfg.CallbackKeyPath)
	}
	if cfg.GameServerKeyPath != "/run/secrets/service_keys/matchmaker_gameserver.key" {
		t.Fatalf("game server key path = %q", cfg.GameServerKeyPath)
	}
	if cfg.ChatKeyPath != "/run/secrets/service_keys/matchmaker_chat.key" {
		t.Fatalf("chat key path = %q", cfg.ChatKeyPath)
	}
	if cfg.EconomyURL != "http://economy:8081" || cfg.EconomyKeyPath != "/run/secrets/service_keys/economy_matchmaker.key" {
		t.Fatalf("economy = %q %q", cfg.EconomyURL, cfg.EconomyKeyPath)
	}
	if cfg.EconomyTimeout != 5*time.Second || cfg.ClaimRetryInterval != time.Second {
		t.Fatalf("claim timings = %v %v", cfg.EconomyTimeout, cfg.ClaimRetryInterval)
	}
	if cfg.AllocatorURL != "http://allocator:8080" || cfg.AllocatorKeyPath != "/run/secrets/service_keys/allocator_matchmaker.key" {
		t.Fatalf("allocator = %q %q", cfg.AllocatorURL, cfg.AllocatorKeyPath)
	}
	if cfg.AllocatorTimeout != 5*time.Second {
		t.Fatalf("allocator timeout = %v, want the 5s default", cfg.AllocatorTimeout)
	}
	if cfg.RepairInterval != 30*time.Second || cfg.RepairMinAge != time.Minute {
		t.Fatalf("repair timings = %v %v, want 30s and 1m (design/19 MM-6)", cfg.RepairInterval, cfg.RepairMinAge)
	}
	if cfg.SessionURL != "http://session:8081" || cfg.SessionKeyPath != "/run/secrets/service_keys/session_matchmaker.key" {
		t.Fatalf("session = %q %q", cfg.SessionURL, cfg.SessionKeyPath)
	}
	if cfg.SessionTimeout != 5*time.Second {
		t.Fatalf("session timeout = %v, want the 5s default", cfg.SessionTimeout)
	}
	if cfg.PlayerJWKSFile != "/run/secrets/jwks/player_jwks.json" ||
		cfg.PlayerIssuer != "https://auth.otomo.internal" || cfg.PlayerAudience != "otomo:player" {
		t.Fatalf("player = %q %q %q", cfg.PlayerJWKSFile, cfg.PlayerIssuer, cfg.PlayerAudience)
	}
	if cfg.JWKSRefresh != 30*time.Second || cfg.JWTClockSkew != 30*time.Second {
		t.Fatalf("player timings = %v %v, want the 30s defaults", cfg.JWKSRefresh, cfg.JWTClockSkew)
	}
	// The pools are read from Patch (03-matchmaker §8.1, §8.2): the live channel every 60 s, and
	// no max_wait override unless a load test sets one.
	if cfg.PatchURL != "http://patch:8081" || cfg.PatchKeyPath != "/run/secrets/service_keys/patch_matchmaker.key" ||
		cfg.RulesChannel != "live" || cfg.RulesPollInterval != time.Minute || cfg.QueueMaxWait != 0 {
		t.Fatalf("rules = %q %q %q %v %v", cfg.PatchURL, cfg.PatchKeyPath, cfg.RulesChannel, cfg.RulesPollInterval, cfg.QueueMaxWait)
	}
}

// MATCHMAKER_QUEUE_MAX_WAIT is the one setting where zero means "the pools' own": a load test sets
// it to see timeouts sooner.
func TestLoadServeReadsTheMaxWaitOverride(t *testing.T) {
	setServeEnv(t)
	t.Setenv("MATCHMAKER_QUEUE_MAX_WAIT", "5s")
	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.QueueMaxWait != 5*time.Second {
		t.Fatalf("QueueMaxWait = %v, want 5s", cfg.QueueMaxWait)
	}
}

func TestLoadServeReportsEveryProblem(t *testing.T) {
	setServeEnv(t)
	t.Setenv("MATCHMAKER_VALKEY_URL", "")
	t.Setenv("MATCHMAKER_CALLBACK_KEY_PATH", "")
	t.Setenv("MATCHMAKER_GAMESERVER_KEY_PATH", "")
	t.Setenv("MATCHMAKER_CHAT_KEY_PATH", "")
	t.Setenv("MATCHMAKER_ECONOMY_URL", "")
	t.Setenv("MATCHMAKER_ECONOMY_KEY_FILE", "")
	t.Setenv("MATCHMAKER_ALLOCATOR_URL", "")
	t.Setenv("MATCHMAKER_ALLOCATOR_KEY_FILE", "")
	t.Setenv("MATCHMAKER_SESSION_URL", "")
	t.Setenv("MATCHMAKER_SESSION_KEY_FILE", "")
	t.Setenv("MATCHMAKER_PLAYER_JWKS_FILE", "")
	t.Setenv("MATCHMAKER_PLAYER_ISSUER", "")
	t.Setenv("MATCHMAKER_PLAYER_AUDIENCE", "")
	t.Setenv("MATCHMAKER_DB_MAX_CONNS", "zero")
	t.Setenv("MATCHMAKER_PATCH_URL", "")
	t.Setenv("MATCHMAKER_PATCH_KEY_FILE", "")
	t.Setenv("MATCHMAKER_QUEUE_MAX_WAIT", "-1s")
	_, err := Load(ModeServe)
	if err == nil {
		t.Fatal("Load accepted a broken environment")
	}
	for _, want := range []string{
		"MATCHMAKER_VALKEY_URL is required",
		"MATCHMAKER_CALLBACK_KEY_PATH is required",
		"MATCHMAKER_GAMESERVER_KEY_PATH is required",
		"MATCHMAKER_CHAT_KEY_PATH is required",
		"MATCHMAKER_ECONOMY_URL is required",
		"MATCHMAKER_ECONOMY_KEY_FILE is required",
		"MATCHMAKER_ALLOCATOR_URL is required",
		"MATCHMAKER_ALLOCATOR_KEY_FILE is required",
		"MATCHMAKER_SESSION_URL is required",
		"MATCHMAKER_SESSION_KEY_FILE is required",
		"MATCHMAKER_PLAYER_ISSUER is required",
		"MATCHMAKER_PLAYER_AUDIENCE is required",
		"MATCHMAKER_PLAYER_JWKS_FILE is required",
		"MATCHMAKER_DB_MAX_CONNS",
		"MATCHMAKER_PATCH_URL is required",
		"MATCHMAKER_PATCH_KEY_FILE is required",
		"MATCHMAKER_QUEUE_MAX_WAIT",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// The Allocator URL is checked at load, not at the first match: a value that http.Client cannot
// dial is a container that starts and then forms nothing, which is the failure this check moves
// forward to the start.
func TestLoadServeRefusesAMalformedAllocatorURL(t *testing.T) {
	for _, url := range []string{
		"allocator:8080",         // no scheme: http.Client would refuse it on the first match
		"http://",                // no host
		"ftp://allocator",        // not a scheme this client speaks
		"http://allocator/proxy", // a path the client would silently append to
		"http://allocator?x=1",   // a query the client would drop
		"http://allocator#frag",  // the same
	} {
		t.Run(url, func(t *testing.T) {
			setServeEnv(t)
			t.Setenv("MATCHMAKER_ALLOCATOR_URL", url)
			if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), "MATCHMAKER_ALLOCATOR_URL") {
				t.Fatalf("Load accepted MATCHMAKER_ALLOCATOR_URL=%q: %v", url, err)
			}
		})
	}
}

// The Session URL is held to the same rule as the Allocator's: the client appends its own roster
// path, so a base URL that already has one would read a route that does not exist — on a container
// that came up healthy and then failed every formation.
func TestLoadServeRefusesAMalformedSessionURL(t *testing.T) {
	for _, url := range []string{
		"session:8081",              // no scheme: http.Client would refuse it on the first roster
		"http://",                   // no host
		"ftp://session",             // not a scheme this client speaks
		"http://session/internal",   // a path the client would silently append to
		"http://session?trace=1",    // a query the client would drop
		"http://session#revision=1", // the same
	} {
		t.Run(url, func(t *testing.T) {
			setServeEnv(t)
			t.Setenv("MATCHMAKER_SESSION_URL", url)
			if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), "MATCHMAKER_SESSION_URL") {
				t.Fatalf("Load accepted MATCHMAKER_SESSION_URL=%q: %v", url, err)
			}
		})
	}
}

// TestLoadServeRefusesOneFileForBothRoles: the Allocator's key and a game server's key must be
// different files, because a shared key would let one caller be the other — and the whole point
// of the two roles is that the caller that names the roster cannot end the match (T1). LoadKeys
// refuses the shared key too; this is the same refusal where the operator can read it.
func TestLoadServeRefusesOneFileForBothRoles(t *testing.T) {
	setServeEnv(t)
	t.Setenv("MATCHMAKER_GAMESERVER_KEY_PATH", "/run/secrets/service_keys/matchmaker_allocator.key")
	_, err := Load(ModeServe)
	if err == nil || !strings.Contains(err.Error(), "name the same file") {
		t.Fatalf("Load accepted one key file for both roles: %v", err)
	}
}

func TestLoadMigrateNeedsOnlyTheDatabase(t *testing.T) {
	t.Setenv("MATCHMAKER_DATABASE_URL", "postgres://u:***@db:5432/matchmaker")
	t.Setenv("MATCHMAKER_VALKEY_URL", "")
	t.Setenv("MATCHMAKER_CALLBACK_KEY_PATH", "")
	t.Setenv("MATCHMAKER_GAMESERVER_KEY_PATH", "")
	t.Setenv("MATCHMAKER_ECONOMY_URL", "")
	t.Setenv("MATCHMAKER_ECONOMY_KEY_FILE", "")
	if _, err := Load(ModeMigrate); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}
