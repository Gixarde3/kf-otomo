package config

import (
	"strings"
	"testing"
)

func cdnEnv(t *testing.T) {
	t.Helper()
	serveEnv(t)
	t.Setenv("PATCH_CDN_ENDPOINT", "https://acct.r2.cloudflarestorage.com")
	t.Setenv("PATCH_CDN_BUCKET", "otomo-content")
	t.Setenv("PATCH_CDN_PUBLIC_BASE", "https://cdn.example.com/")
	t.Setenv("PATCH_CDN_ACCESS_KEY_FILE", "/run/secrets/cdn_access_key")
	t.Setenv("PATCH_CDN_SECRET_KEY_FILE", "/run/secrets/cdn_secret_key")
}

func TestCDNOffByDefault(t *testing.T) {
	serveEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CDNEnabled() {
		t.Error("CDN must be off when no endpoint is set")
	}
}

func TestCDNEnabledNormalises(t *testing.T) {
	cdnEnv(t)
	t.Setenv("PATCH_CDN_CHANNELS", "live, staging")
	t.Setenv("PATCH_CDN_REDIRECT", "false")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.CDNEnabled() {
		t.Fatal("CDN should be on")
	}
	if cfg.CDNPublicBase != "https://cdn.example.com" {
		t.Errorf("public base = %q, want the trailing slash trimmed", cfg.CDNPublicBase)
	}
	if len(cfg.CDNChannels) != 2 || cfg.CDNChannels[1] != "staging" {
		t.Errorf("channels = %v", cfg.CDNChannels)
	}
	if cfg.CDNRedirect {
		t.Error("PATCH_CDN_REDIRECT=false must turn redirects off")
	}
}

func TestCDNProblemsAreAllReported(t *testing.T) {
	cases := []struct {
		name, key, val, want string
	}{
		{"http endpoint", "PATCH_CDN_ENDPOINT", "http://insecure.example.com", "PATCH_CDN_ENDPOINT"},
		{"missing bucket", "PATCH_CDN_BUCKET", "", "PATCH_CDN_BUCKET is required"},
		{"relative key path", "PATCH_CDN_ACCESS_KEY_FILE", "keys/access", "not an absolute path"},
		{"public base is a patch route", "PATCH_CDN_PUBLIC_BASE", "https://play.example.com/patch/v1", "not a Patch route"},
		{"unknown channel", "PATCH_CDN_CHANNELS", "live,prod", "unknown channel"},
		{"bad bool", "PATCH_CDN_REDIRECT", "maybe", "not a boolean"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cdnEnv(t)
			t.Setenv(c.key, c.val)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Load() = %v, want an error containing %q", err, c.want)
			}
		})
	}
}

func TestCDNSettingWithoutEndpointIsATypo(t *testing.T) {
	serveEnv(t)
	t.Setenv("PATCH_CDN_BUCKET", "otomo-content")
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "PATCH_CDN_BUCKET is set but PATCH_CDN_ENDPOINT is not") {
		t.Fatalf("Load() = %v", err)
	}
}
