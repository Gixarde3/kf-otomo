package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/admin_auth/internal/config"
)

func TestLoadTOTPKeyPreviousPath(t *testing.T) {
	serve := func(t *testing.T) {
		t.Helper()
		clearEnv(t)
		t.Setenv("ADMIN_AUTH_DATABASE_URL", "postgres://admin_auth_rw:pw@postgres:5432/admin_auth")
		t.Setenv("ADMIN_AUTH_SIGNING_KEY_PATH", "/run/secrets/admin_auth_signing_key.pem")
		t.Setenv("ADMIN_AUTH_TOTP_KEY_PATH", writeTOTPKey(t))
	}

	t.Run("unset by default", func(t *testing.T) {
		serve(t)
		cfg, err := config.Load(config.ModeServe)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.TOTPKeyPrevPath != "" {
			t.Errorf("TOTPKeyPrevPath = %q, want empty: no rotation in progress", cfg.TOTPKeyPrevPath)
		}
	})

	t.Run("a valid key", func(t *testing.T) {
		serve(t)
		path := writeTOTPKey(t)
		t.Setenv("ADMIN_AUTH_TOTP_KEY_PREVIOUS_PATH", path)
		cfg, err := config.Load(config.ModeServe)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.TOTPKeyPrevPath != path {
			t.Errorf("TOTPKeyPrevPath = %q, want %q", cfg.TOTPKeyPrevPath, path)
		}
	})

	t.Run("a bad key is reported by name", func(t *testing.T) {
		serve(t)
		path := filepath.Join(t.TempDir(), "previous.key")
		if err := os.WriteFile(path, []byte("too short\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ADMIN_AUTH_TOTP_KEY_PREVIOUS_PATH", path)
		_, err := config.Load(config.ModeServe)
		if err == nil || !strings.Contains(err.Error(), "ADMIN_AUTH_TOTP_KEY_PREVIOUS_PATH") {
			t.Fatalf("error = %v, want one naming ADMIN_AUTH_TOTP_KEY_PREVIOUS_PATH", err)
		}
	})
}
