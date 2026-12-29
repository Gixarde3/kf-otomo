package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/config"
)

// TestPrivacyDefaultsKeepTodaysBehaviour: no age gate, no subject key, a stated retention.
func TestPrivacyDefaultsKeepTodaysBehaviour(t *testing.T) {
	setServeEnv(t)
	cfg, err := config.Load(config.ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MinorPolicy != "off" || cfg.AgeUnknownRestricted || cfg.PrivacyKeyPath != "" {
		t.Errorf("policy %q unknown %v key %q", cfg.MinorPolicy, cfg.AgeUnknownRestricted, cfg.PrivacyKeyPath)
	}
	if cfg.RetentionMessages != 365*24*time.Hour || cfg.AgeCacheTTL != 30*time.Second {
		t.Errorf("retention %v cache %v", cfg.RetentionMessages, cfg.AgeCacheTTL)
	}
}

func TestPrivacySettings(t *testing.T) {
	setServeEnv(t)
	t.Setenv("CHAT_MINOR_POLICY", "read_only")
	t.Setenv("CHAT_AGE_UNKNOWN_RESTRICTED", "true")
	t.Setenv("CHAT_RETENTION_MESSAGES", "0")
	cfg, err := config.Load(config.ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MinorPolicy != "read_only" || !cfg.AgeUnknownRestricted || cfg.RetentionMessages != 0 {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestPrivacySettingsRefuseBadValues(t *testing.T) {
	setServeEnv(t)
	t.Setenv("CHAT_MINOR_POLICY", "strict")
	t.Setenv("CHAT_AGE_UNKNOWN_RESTRICTED", "maybe")
	t.Setenv("CHAT_RETENTION_MESSAGES", "-1h")
	_, err := config.Load(config.ModeServe)
	if err == nil {
		t.Fatal("bad values were accepted")
	}
	for _, name := range []string{"CHAT_MINOR_POLICY", "CHAT_AGE_UNKNOWN_RESTRICTED", "CHAT_RETENTION_MESSAGES"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error does not name %s: %v", name, err)
		}
	}
}
