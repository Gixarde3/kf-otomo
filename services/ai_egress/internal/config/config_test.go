package config

import (
	"strings"
	"testing"
)

func TestOffByDefault(t *testing.T) {
	t.Setenv("AI_EGRESS_DATABASE_URL", "postgres://x")
	t.Setenv("AI_EGRESS_STAFF_JWKS_URL", "http://admin-auth:8080/.well-known/jwks.json")
	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Enabled || cfg.Deployment.Kind != "none" || cfg.Team.Kind != "none" || cfg.PolicyFile != "" {
		t.Fatalf("defaults = %+v, want everything off", cfg)
	}
}

func TestProblemsAreReportedTogether(t *testing.T) {
	t.Setenv("AI_EGRESS_DATABASE_URL", "")
	t.Setenv("AI_EGRESS_ENABLED", "maybe")
	t.Setenv("AI_EGRESS_DEPLOYMENT_PROVIDER", "anthropic")
	t.Setenv("AI_EGRESS_TEAM_PROVIDER", "openai")
	t.Setenv("AI_EGRESS_TEAM_URL", "ftp://models")
	_, err := Load(ModeServe)
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"AI_EGRESS_DATABASE_URL", "AI_EGRESS_ENABLED", "AI_EGRESS_DEPLOYMENT_KEY_FILE", "AI_EGRESS_TEAM_URL", "AI_EGRESS_STAFF_JWKS_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %s: %v", want, err)
		}
	}
}
