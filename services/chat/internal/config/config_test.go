package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/config"
)

// setServeEnv fills in everything ModeServe requires, so each test can break one value.
func setServeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CHAT_DATABASE_URL", "postgres://chat_rw:pw@postgres:5432/chat?sslmode=disable")
	t.Setenv("CHAT_VALKEY_URL", "valkey://default:pw@valkey:6379/3")
	t.Setenv("CHAT_ADAPTER_KEY_PATH", "/run/secrets/service_keys/chat_adapter.key")
	t.Setenv("CHAT_SESSION_URL", "http://session:8081")
	t.Setenv("CHAT_SESSION_KEY_FILE", "/run/secrets/service_keys/session_chat.key")
	t.Setenv("CHAT_MATCHMAKER_URL", "http://matchmaker:8081")
	t.Setenv("CHAT_MATCHMAKER_KEY_FILE", "/run/secrets/service_keys/matchmaker_chat.key")
	t.Setenv("CHAT_ECONOMY_URL", "http://economy:8081")
	t.Setenv("CHAT_ECONOMY_KEY_FILE", "/run/secrets/service_keys/economy_chat.key")
	t.Setenv("CHAT_PATCH_URL", "http://patch:8081")
	t.Setenv("CHAT_PATCH_KEY_FILE", "/run/secrets/service_keys/patch_chat.key")
}

func TestLoadServe(t *testing.T) {
	setServeEnv(t)
	cfg, err := config.Load(config.ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.InternalAddr != ":8081" || cfg.MetricsAddr != ":9090" {
		t.Errorf("listeners = %q / %q", cfg.InternalAddr, cfg.MetricsAddr)
	}
	if cfg.MembershipCacheTTL != 5*time.Second {
		t.Errorf("membership cache TTL = %v, want 5s", cfg.MembershipCacheTTL)
	}
	if cfg.RulesChannel != "live" {
		t.Errorf("rules channel = %q, want live", cfg.RulesChannel)
	}
}

// TestLoadServeNamesEverythingMissing: one start-up must tell an operator the whole list.
func TestLoadServeNamesEverythingMissing(t *testing.T) {
	_, err := config.Load(config.ModeServe)
	if err == nil {
		t.Fatal("a configuration with nothing set was accepted")
	}
	for _, want := range []string{
		"CHAT_DATABASE_URL", "CHAT_VALKEY_URL", "CHAT_ADAPTER_KEY_PATH",
		"CHAT_SESSION_URL", "CHAT_SESSION_KEY_FILE",
		"CHAT_MATCHMAKER_URL", "CHAT_MATCHMAKER_KEY_FILE",
		"CHAT_ECONOMY_URL", "CHAT_ECONOMY_KEY_FILE",
		"CHAT_PATCH_URL", "CHAT_PATCH_KEY_FILE",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
}

// TestLoadMigrateNeedsOnlyTheDatabase: the one-shot runs on a fresh host, before any key exists.
func TestLoadMigrateNeedsOnlyTheDatabase(t *testing.T) {
	t.Setenv("CHAT_DATABASE_URL", "postgres://chat_rw:pw@postgres:5432/chat?sslmode=disable")
	if _, err := config.Load(config.ModeMigrate); err != nil {
		t.Fatalf("Load(migrate): %v", err)
	}
}

// TestLoadRefusesABaseURLWithAPath: the clients append their own routes, so a URL with a path
// would silently call a different route on a different service.
func TestLoadRefusesABaseURLWithAPath(t *testing.T) {
	for _, variable := range []string{"CHAT_SESSION_URL", "CHAT_MATCHMAKER_URL", "CHAT_ECONOMY_URL"} {
		t.Run(variable, func(t *testing.T) {
			setServeEnv(t)
			t.Setenv(variable, "http://service:8081/internal")
			_, err := config.Load(config.ModeServe)
			if err == nil || !strings.Contains(err.Error(), variable) {
				t.Fatalf("err = %v, want a %s problem", err, variable)
			}
		})
	}
}

// TestLoadServeReadsTheMatchmakerListener: the match read is a second listener, not a second
// path, so its URL and key are their own variables.
func TestLoadServeReadsTheMatchmakerListener(t *testing.T) {
	setServeEnv(t)
	cfg, err := config.Load(config.ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MatchmakerURL != "http://matchmaker:8081" {
		t.Errorf("matchmaker URL = %q", cfg.MatchmakerURL)
	}
	if cfg.MatchmakerKeyPath != "/run/secrets/service_keys/matchmaker_chat.key" {
		t.Errorf("matchmaker key path = %q", cfg.MatchmakerKeyPath)
	}
	if cfg.MatchmakerTimeout != 2*time.Second {
		t.Errorf("matchmaker timeout = %v, want 2s", cfg.MatchmakerTimeout)
	}
}

func TestPlayerListenerIsOffByDefault(t *testing.T) {
	setServeEnv(t)
	cfg, err := config.Load(config.ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Player.Addr != "" {
		t.Errorf("player addr = %q, want none", cfg.Player.Addr)
	}
	if cfg.Player.Hold != 2500*time.Millisecond || cfg.Player.TypingTTL != 5*time.Second || cfg.Player.MaxWaiters != 4 {
		t.Errorf("player defaults = %+v", cfg.Player)
	}
}

func TestPlayerListenerNeedsTokenSettings(t *testing.T) {
	setServeEnv(t)
	t.Setenv("CHAT_PLAYER_ADDR", ":8080")
	_, err := config.Load(config.ModeServe)
	if err == nil {
		t.Fatal("a player listener with no token verification was accepted")
	}
	for _, want := range []string{"CHAT_PLAYER_JWKS_FILE", "CHAT_PLAYER_ISSUER", "CHAT_PLAYER_AUDIENCE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
	t.Setenv("CHAT_PLAYER_JWKS_FILE", "/run/auth/jwks.json")
	t.Setenv("CHAT_PLAYER_ISSUER", "https://auth.otomo.internal")
	t.Setenv("CHAT_PLAYER_AUDIENCE", "otomo:player")
	if _, err := config.Load(config.ModeServe); err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Setenv("CHAT_PLAYER_ADDR", ":8081")
	if _, err := config.Load(config.ModeServe); err == nil {
		t.Error("the player listener on the internal address was accepted")
	}
}

func TestAnthropicProviderNeedsKeyAndModel(t *testing.T) {
	setServeEnv(t)
	t.Setenv("CHAT_TRANSLATION_PROVIDER", "anthropic")
	_, err := config.Load(config.ModeServe)
	if err == nil || !strings.Contains(err.Error(), "CHAT_TRANSLATION_KEY_FILE") || !strings.Contains(err.Error(), "CHAT_TRANSLATION_MODEL") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("CHAT_TRANSLATION_KEY_FILE", "/run/secrets/anthropic_key")
	t.Setenv("CHAT_TRANSLATION_MODEL", "claude-sonnet-5-5")
	if _, err := config.Load(config.ModeServe); err != nil {
		t.Fatalf("Load: %v", err)
	}
}

// TestTranslationLeaseMustOutlastAJob: a lease shorter than two attempts and the retry delay
// would let another copy claim a job that is still running.
func TestTranslationLeaseMustOutlastAJob(t *testing.T) {
	setServeEnv(t)
	t.Setenv("CHAT_TRANSLATION_PROVIDER", "http")
	t.Setenv("CHAT_TRANSLATION_URL", "http://translator.example.com/translate")
	cfg, err := config.Load(config.ModeServe)
	if err != nil || cfg.Translation.Lease != 30*time.Second || cfg.Translation.PollInterval != 2*time.Second {
		t.Fatalf("defaults: lease %s poll %s, %v", cfg.Translation.Lease, cfg.Translation.PollInterval, err)
	}
	t.Setenv("CHAT_TRANSLATION_LEASE", "10s") // two 8s attempts do not fit
	if _, err := config.Load(config.ModeServe); err == nil || !strings.Contains(err.Error(), "CHAT_TRANSLATION_LEASE") {
		t.Fatalf("err = %v", err)
	}
}

func TestPlayerKinds(t *testing.T) {
	setServeEnv(t)
	cfg, err := config.Load(config.ModeServe)
	if err != nil || len(cfg.Player.Kinds) != 2 || cfg.Player.Kinds[0] != "party" || cfg.Player.Kinds[1] != "match" {
		t.Fatalf("default kinds: %v, %v", cfg.Player.Kinds, err)
	}
	t.Setenv("CHAT_PLAYER_KINDS", "party, global")
	cfg, err = config.Load(config.ModeServe)
	if err != nil || len(cfg.Player.Kinds) != 2 || cfg.Player.Kinds[1] != "global" {
		t.Fatalf("kinds: %v, %v", cfg.Player.Kinds, err)
	}
	t.Setenv("CHAT_PLAYER_KINDS", "party,lobby")
	if _, err := config.Load(config.ModeServe); err == nil || !strings.Contains(err.Error(), "CHAT_PLAYER_KINDS") {
		t.Errorf("an unknown kind was accepted: %v", err)
	}
}
