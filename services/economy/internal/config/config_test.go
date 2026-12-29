package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

// baseEnv sets the minimum a serve configuration needs and returns a directory for key files.
func baseEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ECONOMY_DATABASE_URL", "postgres://economy_rw:secret@postgres:5432/economy?sslmode=disable")
	t.Setenv("ECONOMY_PLAYER_JWKS_FILE", filepath.Join(dir, "player_jwks.json"))
	t.Setenv("ECONOMY_PLAYER_ISSUER", "https://auth.otomo.internal")
	t.Setenv("ECONOMY_PLAYER_AUDIENCE", "otomo:player")
	t.Setenv("ECONOMY_STAFF_JWKS_FILE", filepath.Join(dir, "staff_jwks.json"))
	t.Setenv("ECONOMY_STAFF_ISSUER", "https://php-admin.otomo.internal")
	t.Setenv("ECONOMY_STAFF_AUDIENCE", "otomo:staff")
	t.Setenv("ECONOMY_SERVICE_KEY_PATHS", "gameserver=/run/secrets/service_keys/economy_gameserver.key,matchmaker=/run/secrets/service_keys/economy_matchmaker.key,session=/run/secrets/service_keys/economy_session.key,chat=/run/secrets/service_keys/economy_chat.key")
	t.Setenv("ECONOMY_CURRENCIES", "coin")
	t.Setenv("ECONOMY_REWARD_CLASSES", `{"match.default":[{"currency":"coin","amount":100}]}`)
	t.Setenv("ECONOMY_BUDGET_CEILINGS", `[{"faucet":"*","currency":"coin","amount":250,"window":"24h"}]`)
	return dir
}

func TestLoadServe(t *testing.T) {
	baseEnv(t)

	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ListenAddr != ":8080" || cfg.InternalAddr != ":8081" || cfg.MetricsAddr != ":9090" {
		t.Errorf("listeners = %q/%q/%q, want the defaults", cfg.ListenAddr, cfg.InternalAddr, cfg.MetricsAddr)
	}
	// Every role: the game server asks for a payout, the matchmaker records the match that
	// authorises it (T1), Session reads one catalogue entry and whether a player holds it for
	// a display slot, and chat asks whether a player holds an item it wants to attach. A
	// configuration naming fewer is refused at Load, because the route that role needs would
	// otherwise 401 every caller.
	if len(cfg.ServiceKeyPaths) != len(servicekey.Roles) ||
		cfg.ServiceKeyPaths[servicekey.RoleGameServer] == "" ||
		cfg.ServiceKeyPaths[servicekey.RoleMatchmaker] == "" ||
		cfg.ServiceKeyPaths[servicekey.RoleSession] == "" ||
		cfg.ServiceKeyPaths[servicekey.RoleChat] == "" {
		t.Errorf("service keys = %v, want one key per role (%s)", cfg.ServiceKeyPaths, roleList(servicekey.Roles))
	}
	if cfg.Rules == nil || !cfg.Rules.Known("coin") {
		t.Error("the rules were not loaded")
	}
	if _, ok := cfg.Rules.Class("match.default"); !ok {
		t.Error("the reward class was not loaded")
	}
}

// TestLoadMigrateNeedsNoIdentityDomain: the one-shot migration connects, migrates and exits, so it
// must not require a JWKS file or service keys that only a serving container has.
func TestLoadMigrateNeedsNoIdentityDomain(t *testing.T) {
	t.Setenv("ECONOMY_DATABASE_URL", "postgres://economy_rw:secret@postgres:5432/economy?sslmode=disable")
	t.Setenv("ECONOMY_CURRENCIES", "coin")
	t.Setenv("ECONOMY_REWARD_CLASSES", `{"match.default":[{"currency":"coin","amount":100}]}`)

	if _, err := Load(ModeMigrate); err != nil {
		t.Fatalf("Load(ModeMigrate): %v", err)
	}
}

// TestLoadRefuses covers the configurations that must stop a container. Each one is a mistake that
// would otherwise surface as a 401 per request or a quietly missing payout.
func TestLoadRefuses(t *testing.T) {
	cases := map[string]struct {
		mutate  func(t *testing.T, dir string)
		wantMsg string
	}{
		"no database": {func(t *testing.T, _ string) { t.Setenv("ECONOMY_DATABASE_URL", "") }, "ECONOMY_DATABASE_URL is required"},
		"no jwks at all": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_PLAYER_JWKS_FILE", "")
		}, "ECONOMY_PLAYER_JWKS_FILE is required"},
		"jwks twice": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_PLAYER_JWKS_URL", "http://auth:8080/.well-known/jwks.json")
		}, "not both"},
		"bad jwks url": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_PLAYER_JWKS_FILE", "")
			t.Setenv("ECONOMY_PLAYER_JWKS_URL", "auth:8080/jwks")
		}, "not an absolute URL"},
		"no issuer":   {func(t *testing.T, _ string) { t.Setenv("ECONOMY_PLAYER_ISSUER", "") }, "ECONOMY_PLAYER_ISSUER is required"},
		"no audience": {func(t *testing.T, _ string) { t.Setenv("ECONOMY_PLAYER_AUDIENCE", "") }, "ECONOMY_PLAYER_AUDIENCE is required"},
		"no keys":     {func(t *testing.T, _ string) { t.Setenv("ECONOMY_SERVICE_KEY_PATHS", "") }, "ECONOMY_SERVICE_KEY_PATHS is required"},
		"unknown role": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_SERVICE_KEY_PATHS", "gateway=/run/secrets/service_keys/x.key")
		}, "unknown role"},
		"keys without a path": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_SERVICE_KEY_PATHS", "gameserver")
		}, "is not role=path"},
		// T1 needs both callers: without the matchmaker's key no match can be recorded, and
		// without the game server's no payout can be asked for.
		"no matchmaker key": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_SERVICE_KEY_PATHS", "gameserver=/run/secrets/service_keys/economy_gameserver.key")
		}, "missing a key for matchmaker"},
		"no gameserver key": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_SERVICE_KEY_PATHS", "matchmaker=/run/secrets/service_keys/economy_matchmaker.key")
		}, "missing a key for gameserver"},
		// Chat reads one boolean about a possession. Without its key the attachment check
		// answers 401 to every send, which chat reports as ownership_unavailable.
		"no chat key": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_SERVICE_KEY_PATHS", "gameserver=/run/secrets/service_keys/economy_gameserver.key,matchmaker=/run/secrets/service_keys/economy_matchmaker.key,session=/run/secrets/service_keys/economy_session.key")
		}, "missing a key for chat"},
		"a role named twice": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_SERVICE_KEY_PATHS", "gameserver=/a.key,matchmaker=/b.key,matchmaker=/c.key")
		}, `role "matchmaker" is named twice`},
		"same listener twice": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_INTERNAL_ADDR", ":8080")
		}, "must be distinct"},
		"bad duration": {func(t *testing.T, _ string) { t.Setenv("ECONOMY_DB_MAX_CONNS", "lots") }, "not a positive integer"},
		"no currencies": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_CURRENCIES", "")
		}, "no currencies are configured"},
		"unknown class currency": {func(t *testing.T, _ string) {
			t.Setenv("ECONOMY_REWARD_CLASSES", `{"match.default":[{"currency":"gold","amount":1}]}`)
		}, "unknown currency"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := baseEnv(t)
			tc.mutate(t, dir)
			_, err := Load(ModeServe)
			if err == nil {
				t.Fatalf("%s: Load accepted the configuration", name)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("%s: error %q does not mention %q", name, err, tc.wantMsg)
			}
		})
	}
}
