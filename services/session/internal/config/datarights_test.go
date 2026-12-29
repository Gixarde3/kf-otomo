package config

import (
	"strings"
	"testing"
	"time"
)

func TestDataRightsDefaultsAndZeroes(t *testing.T) {
	clearEnv(t)
	t.Setenv("SESSION_DATABASE_URL", "postgres://session_rw:pw@postgres:5432/session")
	cfg, err := Load(ModeMigrate)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AgeTrustClient || cfg.DataEraseCooldown != 72*time.Hour || cfg.DataExportInterval != 24*time.Hour || cfg.DataExportCooldown != 24*time.Hour ||
		cfg.DataBundleTTL != 7*24*time.Hour || cfg.RetentionAuditLog != 0 || cfg.RetentionRankAwards != 180*24*time.Hour ||
		cfg.RetentionDataRequests != 2*365*24*time.Hour || cfg.PrivacyChatURL != "" {
		t.Fatalf("defaults = %+v", cfg)
	}

	// Zero is a real value for the cool-down and the periods: no wait, keep.
	t.Setenv("SESSION_DATA_ERASE_COOLDOWN", "0s")
	t.Setenv("SESSION_RETENTION_RANK_AWARDS", "0")
	cfg, err = Load(ModeMigrate)
	if err != nil || cfg.DataEraseCooldown != 0 || cfg.RetentionRankAwards != 0 {
		t.Fatalf("zeroes = %v, %v / %v", err, cfg.DataEraseCooldown, cfg.RetentionRankAwards)
	}

	t.Setenv("SESSION_RETENTION_AUDIT_LOG", "-1h")
	t.Setenv("SESSION_PRIVACY_LEASE", "0s")
	_, err = Load(ModeMigrate)
	if err == nil || !strings.Contains(err.Error(), "SESSION_RETENTION_AUDIT_LOG") || !strings.Contains(err.Error(), "SESSION_PRIVACY_LEASE") {
		t.Fatalf("bad values: %v", err)
	}
}
