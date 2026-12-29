package config

import (
	"strings"
	"testing"
)

func TestServeDefaultsNeedOnlyTheRequiredFew(t *testing.T) {
	t.Setenv("FLEET_DATABASE_URL", "postgres://x")
	t.Setenv("FLEET_LINK_HOSTS", "play.example.com")
	t.Setenv("FLEET_STAFF_JWKS_URL", "http://admin-auth:8080/.well-known/jwks.json")
	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Jurisdiction != "default" || cfg.LocalRegion != "default" || cfg.LinkPublicURL != "https://play.example.com:7443" {
		t.Fatalf("cfg %+v", cfg)
	}
}

func TestServeReportsEveryProblem(t *testing.T) {
	t.Setenv("FLEET_JURISDICTION", "Bad Name")
	t.Setenv("FLEET_CERT_LIFETIME", "1m")
	t.Setenv("FLEET_TOKEN_TTL", "1m")
	_, err := Load(ModeServe)
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"FLEET_DATABASE_URL", "FLEET_JURISDICTION", "FLEET_LINK_HOSTS", "FLEET_STAFF_JWKS_URL", "FLEET_CERT_LIFETIME", "FLEET_TOKEN_TTL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
}

func TestMigrateNeedsOnlyTheDatabase(t *testing.T) {
	t.Setenv("FLEET_DATABASE_URL", "postgres://x")
	if _, err := Load(ModeMigrate); err != nil {
		t.Fatal(err)
	}
}

func TestLinkPublicURLMustBeHTTPS(t *testing.T) {
	t.Setenv("FLEET_DATABASE_URL", "postgres://x")
	t.Setenv("FLEET_LINK_HOSTS", "play.example.com")
	t.Setenv("FLEET_STAFF_JWKS_URL", "http://x")
	t.Setenv("FLEET_LINK_PUBLIC_URL", "http://play.example.com:7443")
	if _, err := Load(ModeServe); err == nil {
		t.Fatal("accepted an http link URL")
	}
}

func TestAgent(t *testing.T) {
	cfg, err := LoadAgent()
	if err != nil || cfg.Node != "node-1" || cfg.HeartbeatInterval.Seconds() != 15 {
		t.Fatalf("defaults: %+v, %v", cfg, err)
	}
	t.Setenv("FLEET_AGENT_NODE", "Node_1")
	t.Setenv("FLEET_AGENT_CONTROL_URL", "http://x")
	t.Setenv("FLEET_AGENT_TOKEN", "a")
	t.Setenv("FLEET_AGENT_TOKEN_FILE", "/x")
	_, err = LoadAgent()
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"FLEET_AGENT_NODE", "FLEET_AGENT_CONTROL_URL", "not both"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
}
