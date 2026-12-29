package config

import (
	"strings"
	"testing"
)

func TestSessionCheckIsRequiredWhenRulesComeFromConfig(t *testing.T) {
	baseEnv(t)
	for _, k := range []string{"ECONOMY_CURRENCIES", "ECONOMY_REWARD_CLASSES", "ECONOMY_BUDGET_CEILINGS"} {
		t.Setenv(k, "")
	}
	t.Setenv("ECONOMY_CONFIG_URL", "http://config:8081")
	t.Setenv("ECONOMY_CONFIG_KEY_PATH", "/run/secrets/service_keys/config_service.key")

	_, err := Load(ModeServe)
	if err == nil || !strings.Contains(err.Error(), "ECONOMY_SESSION_URL and ECONOMY_SESSION_KEY_PATH are required together") {
		t.Fatalf("a deployment with no session address: err = %v", err)
	}

	t.Setenv("ECONOMY_SESSION_URL", "http://session:8081")
	if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), "required together") {
		t.Fatalf("a URL with no key: err = %v", err)
	}

	t.Setenv("ECONOMY_SESSION_KEY_PATH", "/run/secrets/service_keys/session_economy.key")
	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if cfg.SessionURL != "http://session:8081" || cfg.SessionTimeout.String() != "2s" {
		t.Errorf("session = %q timeout %s", cfg.SessionURL, cfg.SessionTimeout)
	}

	t.Setenv("ECONOMY_SESSION_URL", "session:8081")
	if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), "not an absolute URL") {
		t.Fatalf("relative URL: err = %v", err)
	}
}

// A developer's run on environment rules may leave the check off; the service says so at start-up.
func TestSessionCheckIsOptionalOnEnvironmentRules(t *testing.T) {
	baseEnv(t)
	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SessionURL != "" {
		t.Errorf("SessionURL = %q, want empty", cfg.SessionURL)
	}
	t.Setenv("ECONOMY_SESSION_URL", "http://session:8081")
	if _, err := Load(ModeServe); err == nil {
		t.Error("a URL with no key was accepted on environment rules")
	}
}
