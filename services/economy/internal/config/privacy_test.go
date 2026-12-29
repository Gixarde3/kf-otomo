package config

import (
	"strings"
	"testing"
	"time"
)

func TestParseSpendCaps(t *testing.T) {
	caps, err := parseSpendCaps(" gems=500, coin=0 ")
	if err != nil || caps["gems"] != 500 || caps["coin"] != 0 || len(caps) != 2 {
		t.Fatalf("parseSpendCaps = %v, %v", caps, err)
	}
	if caps, err := parseSpendCaps(""); err != nil || len(caps) != 0 {
		t.Fatalf("empty = %v, %v", caps, err)
	}
	for _, bad := range []string{"gems", "gems=-1", "gems=x", "=5", "gems=1,gems=2"} {
		if _, err := parseSpendCaps(bad); err == nil || !strings.Contains(err.Error(), "ECONOMY_MINOR_SPEND_CAPS") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestRetentionVar(t *testing.T) {
	var problems []string
	t.Setenv("X_RET", "0")
	if d := retentionVar("X_RET", time.Hour, &problems); d != 0 {
		t.Fatalf("0 = %s", d)
	}
	t.Setenv("X_RET", "48h")
	if d := retentionVar("X_RET", time.Hour, &problems); d != 48*time.Hour {
		t.Fatalf("48h = %s", d)
	}
	t.Setenv("X_RET", "-1h")
	if retentionVar("X_RET", time.Hour, &problems); len(problems) != 1 {
		t.Fatalf("problems = %v", problems)
	}
}

func TestMinorCapsAndRetentionDefaults(t *testing.T) {
	baseEnv(t)
	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.MinorSpendCaps) != 0 || cfg.MinorSpendWindow != 720*time.Hour || cfg.AgeUnknownCapped {
		t.Errorf("defaults: caps %v window %s unknown %v; want no caps (today's behaviour)", cfg.MinorSpendCaps, cfg.MinorSpendWindow, cfg.AgeUnknownCapped)
	}
	if r := cfg.Retention; r.Idempotency != 8760*time.Hour || r.Budgets != 2160*time.Hour || r.MatchRecords != 8760*time.Hour {
		t.Errorf("retention defaults = %+v", r)
	}

	t.Setenv("ECONOMY_MINOR_SPEND_CAPS", "gems=100")
	if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), "ECONOMY_MINOR_SPEND_CAPS needs ECONOMY_SESSION_URL") {
		t.Fatalf("caps without Session: err = %v", err)
	}
	t.Setenv("ECONOMY_SESSION_URL", "http://session:8081")
	t.Setenv("ECONOMY_SESSION_KEY_PATH", "/run/secrets/service_keys/session_economy.key")
	if cfg, err := Load(ModeServe); err != nil || cfg.MinorSpendCaps["gems"] != 100 {
		t.Fatalf("caps with Session = %v, %v", cfg.MinorSpendCaps, err)
	}

	t.Setenv("ECONOMY_RETENTION_IDEMPOTENCY", "24h")
	if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), "would pay again") {
		t.Fatalf("idempotency shorter than match records: err = %v", err)
	}
}
