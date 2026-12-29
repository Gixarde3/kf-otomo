package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/config"
)

func baseEnv(t *testing.T, kv ...string) {
	t.Helper()
	for _, k := range envVars {
		t.Setenv(k, "")
	}
	for _, k := range []string{"AUTH_GOOGLE_CLIENT_ID", "AUTH_GOOGLE_CLIENT_SECRET_FILE", "AUTH_GOOGLE_TOKEN_URL", "AUTH_GOOGLE_JWKS_URL",
		"AUTH_GOOGLE_TIMEOUT", "AUTH_OAUTH_PROVIDERS"} {
		t.Setenv(k, "")
	}
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_rw:pw@postgres:5432/auth")
	for i := 0; i+1 < len(kv); i += 2 {
		t.Setenv(kv[i], kv[i+1])
	}
}

func TestGoogleDefaultsToOffWithGooglesEndpoints(t *testing.T) {
	baseEnv(t)
	cfg, err := config.Load(config.ModeReap)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GoogleClientID != "" || cfg.GoogleClientSecretFile != "" || len(cfg.OAuthProviders) != 0 {
		t.Errorf("a provider is on by default: %+v", cfg)
	}
	if cfg.GoogleTokenURL != config.DefaultGoogleTokenURL || cfg.GoogleJWKSURL != config.DefaultGoogleJWKSURL || cfg.GoogleTimeout != 5*time.Second {
		t.Errorf("defaults: %q %q %v", cfg.GoogleTokenURL, cfg.GoogleJWKSURL, cfg.GoogleTimeout)
	}
}

func TestGoogleURLsMustBeHTTPSOutsideDev(t *testing.T) {
	baseEnv(t, "AUTH_GOOGLE_TOKEN_URL", "http://fake.internal/token", "AUTH_GOOGLE_JWKS_URL", "http://fake.internal/certs")
	_, err := config.Load(config.ModeReap)
	if err == nil || !strings.Contains(err.Error(), "AUTH_GOOGLE_TOKEN_URL") || !strings.Contains(err.Error(), "AUTH_GOOGLE_JWKS_URL") {
		t.Fatalf("err = %v", err)
	}
	baseEnv(t, "AUTH_ENV", "dev", "AUTH_GOOGLE_TOKEN_URL", "http://127.0.0.1:9/token", "AUTH_GOOGLE_TIMEOUT", "11s")
	_, err = config.Load(config.ModeReap)
	if err == nil || !strings.Contains(err.Error(), "AUTH_GOOGLE_TIMEOUT") || strings.Contains(err.Error(), "TOKEN_URL") {
		t.Fatalf("dev allows http, the timeout is capped: %v", err)
	}
}

func TestGenericProvidersLoadFromNamedVariables(t *testing.T) {
	baseEnv(t,
		"AUTH_OAUTH_PROVIDERS", "discord, keycloak",
		"AUTH_OAUTH_DISCORD_CLIENT_ID", "dc",
		"AUTH_OAUTH_DISCORD_CLIENT_SECRET_FILE", "/run/secrets/d",
		"AUTH_OAUTH_DISCORD_TOKEN_URL", "https://discord.com/api/oauth2/token",
		"AUTH_OAUTH_DISCORD_USERINFO_URL", "https://discord.com/api/users/@me",
		"AUTH_OAUTH_DISCORD_REDIRECT_URIS", "https://game.example/cb, https://game.example/cb2",
		"AUTH_OAUTH_KEYCLOAK_TOKEN_URL", "https://id.example/token",
		"AUTH_OAUTH_KEYCLOAK_JWKS_URL", "https://id.example/certs",
		"AUTH_OAUTH_KEYCLOAK_ISSUERS", "https://id.example/realms/game",
		"AUTH_OAUTH_KEYCLOAK_ALLOW_LOOPBACK", "true",
	)
	cfg, err := config.Load(config.ModeReap)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.OAuthProviders) != 2 {
		t.Fatalf("providers = %+v", cfg.OAuthProviders)
	}
	d, k := cfg.OAuthProviders[0], cfg.OAuthProviders[1]
	if d.Name != "discord" || d.ClientID != "dc" || d.SecretFile != "/run/secrets/d" || d.SubjectField != "id" || len(d.RedirectURIs) != 2 || d.AllowLoopback {
		t.Errorf("discord = %+v", d)
	}
	if k.Name != "keycloak" || k.JWKSURL == "" || len(k.Issuers) != 1 || !k.AllowLoopback || k.UserinfoURL != "" {
		t.Errorf("keycloak = %+v", k)
	}
}

// Unsafe configuration stops startup.
func TestGenericProviderUnsafeConfigurationIsAStartupError(t *testing.T) {
	ok := []string{"AUTH_OAUTH_PROVIDERS", "aa", "AUTH_OAUTH_AA_TOKEN_URL", "https://x.example/t", "AUTH_OAUTH_AA_USERINFO_URL", "https://x.example/u", "AUTH_OAUTH_AA_ALLOW_LOOPBACK", "true"}
	with := func(kv ...string) []string { return append(append([]string{}, ok...), kv...) }
	cases := map[string][]string{
		"reserved name":        {"AUTH_OAUTH_PROVIDERS", "steam"},
		"bad name":             {"AUTH_OAUTH_PROVIDERS", "Bad-Name"},
		"duplicate":            {"AUTH_OAUTH_PROVIDERS", "aa,aa"},
		"too many":             {"AUTH_OAUTH_PROVIDERS", "aa,bb,cc,dd,ee,ff,gg,hh,ii"},
		"http token url":       with("AUTH_OAUTH_AA_TOKEN_URL", "http://x.example/t"),
		"http userinfo url":    with("AUTH_OAUTH_AA_USERINFO_URL", "http://x.example/u"),
		"fragment redirect":    with("AUTH_OAUTH_AA_REDIRECT_URIS", "https://g.example/cb#x"),
		"mutable subject":      with("AUTH_OAUTH_AA_SUBJECT_FIELD", "username"),
		"mutable subject case": with("AUTH_OAUTH_AA_SUBJECT_FIELD", "Email"),
		"bad bool":             with("AUTH_OAUTH_AA_ALLOW_MUTABLE_SUBJECT", "maybe"),
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			baseEnv(t, kv...)
			if _, err := config.Load(config.ModeReap); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	baseEnv(t, with("AUTH_OAUTH_AA_SUBJECT_FIELD", "username")...)
	_, err := config.Load(config.ModeReap)
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Errorf("the error does not point at the immutable id: %v", err)
	}
}

func TestMutableSubjectFieldNeedsAnExplicitOptIn(t *testing.T) {
	baseEnv(t, "AUTH_OAUTH_PROVIDERS", "aa", "AUTH_OAUTH_AA_TOKEN_URL", "https://x.example/t", "AUTH_OAUTH_AA_USERINFO_URL", "https://x.example/u",
		"AUTH_OAUTH_AA_ALLOW_LOOPBACK", "true", "AUTH_OAUTH_AA_SUBJECT_FIELD", "login", "AUTH_OAUTH_AA_ALLOW_MUTABLE_SUBJECT", "true")
	cfg, err := config.Load(config.ModeReap)
	if err != nil || cfg.OAuthProviders[0].SubjectField != "login" || cfg.OAuthProviders[0].DisabledReason != "" {
		t.Fatalf("%v %+v", err, cfg.OAuthProviders)
	}
	// An immutable id field is fine without the opt-in.
	baseEnv(t, "AUTH_OAUTH_PROVIDERS", "aa", "AUTH_OAUTH_AA_TOKEN_URL", "https://x.example/t", "AUTH_OAUTH_AA_USERINFO_URL", "https://x.example/u",
		"AUTH_OAUTH_AA_ALLOW_LOOPBACK", "true", "AUTH_OAUTH_AA_SUBJECT_FIELD", "user_id")
	if _, err := config.Load(config.ModeReap); err != nil {
		t.Fatal(err)
	}
}

// What is only missing disables that provider and nothing else: Load succeeds, so device
// login and the other providers still start, and the reason names what to set.
func TestHalfConfiguredGenericProviderIsDisabledNotFatal(t *testing.T) {
	cases := map[string]struct {
		kv   []string
		want string
	}{
		"listed with no settings at all": {[]string{"AUTH_OAUTH_PROVIDERS", "aa"}, "AUTH_OAUTH_AA_TOKEN_URL"},
		"no token url": {[]string{"AUTH_OAUTH_PROVIDERS", "aa", "AUTH_OAUTH_AA_USERINFO_URL", "https://x.example/u", "AUTH_OAUTH_AA_ALLOW_LOOPBACK", "true"},
			"AUTH_OAUTH_AA_TOKEN_URL"},
		"no verification": {[]string{"AUTH_OAUTH_PROVIDERS", "aa", "AUTH_OAUTH_AA_TOKEN_URL", "https://x.example/t", "AUTH_OAUTH_AA_ALLOW_LOOPBACK", "true"},
			"AUTH_OAUTH_AA_USERINFO_URL"},
		"jwks without issuers": {[]string{"AUTH_OAUTH_PROVIDERS", "aa", "AUTH_OAUTH_AA_TOKEN_URL", "https://x.example/t", "AUTH_OAUTH_AA_JWKS_URL", "https://x.example/j", "AUTH_OAUTH_AA_ALLOW_LOOPBACK", "true"},
			"AUTH_OAUTH_AA_ISSUERS"},
		"both verifications": {[]string{"AUTH_OAUTH_PROVIDERS", "aa", "AUTH_OAUTH_AA_TOKEN_URL", "https://x.example/t", "AUTH_OAUTH_AA_USERINFO_URL", "https://x.example/u", "AUTH_OAUTH_AA_JWKS_URL", "https://x.example/j", "AUTH_OAUTH_AA_ISSUERS", "i", "AUTH_OAUTH_AA_ALLOW_LOOPBACK", "true"},
			"both are set"},
		"no redirects": {[]string{"AUTH_OAUTH_PROVIDERS", "aa", "AUTH_OAUTH_AA_TOKEN_URL", "https://x.example/t", "AUTH_OAUTH_AA_USERINFO_URL", "https://x.example/u"},
			"AUTH_OAUTH_AA_REDIRECT_URIS"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			baseEnv(t, c.kv...)
			cfg, err := config.Load(config.ModeReap)
			if err != nil {
				t.Fatalf("a half-configured provider stopped the service: %v", err)
			}
			if len(cfg.OAuthProviders) != 1 || !strings.Contains(cfg.OAuthProviders[0].DisabledReason, c.want) {
				t.Errorf("DisabledReason = %q, want it to name %q", cfg.OAuthProviders[0].DisabledReason, c.want)
			}
		})
	}
}
