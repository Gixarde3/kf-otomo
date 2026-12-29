// Package config reads and validates the service's configuration from the
// environment.
//
// Load runs once per command and reports every problem at once rather than stopping
// at the first, so a single start-up tells an operator everything wrong with a
// container's environment. Durations are Go duration strings ("15m", "720h") and the
// log level is a slog name (debug, info, warn, error).
package config

import (
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"

	"github.com/otomo-live/otomo/services/auth/internal/sharedlimit"
)

// Mode names the command a configuration is being loaded for. It matters because the
// commands need different things: only serve needs a signing key to sign with.
type Mode string

const (
	ModeServe   Mode = "serve"   // long-running HTTP service
	ModeMigrate Mode = "migrate" // one-shot schema migration
	ModeGenkey  Mode = "genkey"  // one-shot signing-key generation
	ModeReap    Mode = "reap"    // one-shot retention sweep
)

// Config is the fully resolved configuration for one command. Every field is filled
// in by Load, from its environment variable or from that variable's default; no field
// is left for a caller to supply.
type Config struct {
	ListenAddr      string // AUTH_LISTEN_ADDR — the public listener
	MetricsAddr     string // AUTH_METRICS_ADDR — health, metrics and pprof
	DatabaseURL     string // AUTH_DATABASE_URL
	DBMaxConns      int32  // AUTH_DB_MAX_CONNS
	SigningKeyPath  string // AUTH_SIGNING_KEY_PATH — a PKCS#8 PEM private key
	Issuer          string // AUTH_ISSUER — the iss claim on every token issued
	Audience        string // AUTH_AUDIENCE — the aud claim on every token issued
	AccessTokenTTL  time.Duration
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        slog.Level

	RefreshTokenTTL time.Duration // AUTH_REFRESH_TOKEN_TTL — 30 days, sliding

	// DevicePepperFile is AUTH_DEVICE_PEPPER_FILE: the 32-byte secret every
	// device external_id is an HMAC under (01-auth §5.4). A path, never the value.
	DevicePepperFile string
	// JWKSExportPath is AUTH_JWKS_EXPORT_PATH: where serve writes the JWKS for the
	// verifiers to read, atomically, before it reports ready and on every rebuild.
	// Empty turns the export off (01-auth §5.2).
	JWKSExportPath string

	// DeviceLegacyLookup is AUTH_DEVICE_LEGACY_LOOKUP: while true, a login whose
	// peppered external_id has no binding also looks up the pre-pepper SHA-256 form
	// and rewrites that row on a hit. Defaults to true.
	DeviceLegacyLookup bool

	// RefreshReuseGrace is AUTH_REFRESH_REUSE_GRACE: how long after a rotation the
	// spent token is a race rather than a theft (01-auth §5.5). 30 s by default, 0
	// turns the window off, and anything above MaxRefreshReuseGrace is refused.
	RefreshReuseGrace time.Duration

	// CreateQuotaPerIPHour is AUTH_CREATE_QUOTA_PER_IP_HOUR: at most this many new
	// accounts per client address per one-hour window (01-auth R24). 0 turns it off.
	CreateQuotaPerIPHour int

	// Gate is the GATE_* keys (design/25-ops-gates.md), one .env value shared
	// with Gateway and Session (R59). Empty, this service holds no snapshot and gates
	// nothing.
	Gate enforcer.Settings
	// TrustedProxies is AUTH_TRUSTED_PROXIES: the peers whose X-Forwarded-For names the
	// client (R25). In compose, the gateway's fixed address. Empty trusts nobody, so the
	// socket peer is the client.
	TrustedProxies []netip.Prefix

	// The reaper (01-auth R30; design/41 retention): AUTH_RETENTION_REFRESH_TOKENS is how
	// long a revoked or expired refresh row is kept, AUTH_RETENTION_LOGIN_EVENTS a sign-in
	// audit row (0 keeps either), AUTH_RETENTION_CREATE_BUDGET an account-creation budget
	// window (at least 2h), and AUTH_REAPER_INTERVAL the time between sweeps inside serve.
	// The first two were AUTH_REFRESH_RETENTION and AUTH_LOGIN_EVENT_RETENTION, which are
	// still read.
	RefreshRetention      time.Duration
	LoginEventRetention   time.Duration
	CreateBudgetRetention time.Duration
	ReaperInterval        time.Duration

	// Env is AUTH_ENV: dev, staging or production (the default). It gates anything
	// that must never run on a real deployment, today only the prototype provider.
	Env string
	// PrototypeEnabled is AUTH_PROTOTYPE_ENABLED: serve POST /auth/prototype, the
	// fixture provider that proves the identity boundary (01-auth §11.7). serve refuses
	// it unless Env is dev.
	PrototypeEnabled bool

	// Steam sign-in (design/21 §3.1, §11). Steam is configured only when SteamAppID is
	// set and the file at SteamWebAPIKeyFile holds a key; otherwise its routes answer
	// 503 provider_not_configured and readiness is unaffected.
	SteamAppID              string        // AUTH_STEAM_APP_ID
	SteamWebAPIKeyFile      string        // AUTH_STEAM_WEBAPI_KEY_FILE: the publisher key; a path, never the value
	SteamIdentity           string        // AUTH_STEAM_IDENTITY: what the game passes to GetAuthTicketForWebApi
	SteamAPIURL             string        // AUTH_STEAM_API_URL
	SteamTimeout            time.Duration // AUTH_STEAM_TIMEOUT, at most MaxProviderTimeout
	SteamTicketReplayWindow time.Duration // AUTH_STEAM_TICKET_REPLAY_WINDOW
	SteamRefuseVACBanned    bool          // AUTH_STEAM_REFUSE_VAC_BANNED

	// The per-address limit on the provider routes (design/21 §7): AUTH_PROVIDER_RATE_PER_MINUTE
	// (0 turns it off) and AUTH_PROVIDER_RATE_BURST.
	ProviderRatePerMinute int
	ProviderRateBurst     int
	// ValkeyURL (AUTH_VALKEY_URL) keeps that limit's buckets in Valkey, so it holds across
	// every copy of Auth (internal/sharedlimit); while Valkey cannot answer each copy uses
	// its own in-process bucket. Empty (the default) keeps the limit in-process.
	ValkeyURL string

	// The internal API listener (design/21 §9): AUTH_INTERNAL_ADDR carries the
	// service-key routes, today only Session's read of a player's linked accounts, and runs
	// only when AUTH_SESSION_KEY_FILE names the key Session presents. It is a listener of
	// its own because the metrics listener has no authentication at all.
	InternalAddr   string // AUTH_INTERNAL_ADDR
	SessionKeyFile string // AUTH_SESSION_KEY_FILE: auth_session.key, a path, never the value

	// Google sign-in (design/21 §3.2, §11): configured when GoogleClientID is set and the
	// file at GoogleClientSecretFile holds a secret.
	GoogleClientID         string        // AUTH_GOOGLE_CLIENT_ID (not a secret)
	GoogleClientSecretFile string        // AUTH_GOOGLE_CLIENT_SECRET_FILE: a path, never the value
	GoogleTokenURL         string        // AUTH_GOOGLE_TOKEN_URL
	GoogleJWKSURL          string        // AUTH_GOOGLE_JWKS_URL
	GoogleTimeout          time.Duration // AUTH_GOOGLE_TIMEOUT, at most MaxProviderTimeout

	// Sign in with Apple: configured when AppleClientIDs is not empty. The identity token is
	// verified offline against Apple's key set, so there is no secret.
	AppleClientIDs    []string      // AUTH_APPLE_CLIENT_IDS: bundle id, services id (not secrets)
	AppleJWKSURL      string        // AUTH_APPLE_JWKS_URL
	AppleRequireNonce bool          // AUTH_APPLE_REQUIRE_NONCE, true by default
	AppleTimeout      time.Duration // AUTH_APPLE_TIMEOUT: the key-set fetch, at most MaxProviderTimeout

	// Generic OAuth 2.0 / OIDC providers (Discord and others) named in AUTH_OAUTH_PROVIDERS.
	OAuthProviders []OAuthProvider
}

// MaxProviderTimeout bounds an outbound call to Steam or Google: a sign-in that waits
// longer than this has already failed from the player's side.
const MaxProviderTimeout = 10 * time.Second

// DefaultSteamAPIURL is Steam's partner host, the one that accepts a publisher key.
const DefaultSteamAPIURL = "https://partner.steam-api.com"

// Values of AUTH_ENV.
const (
	EnvDev        = "dev"
	EnvStaging    = "staging"
	EnvProduction = "production"
)

// MaxRefreshReuseGrace bounds AUTH_REFRESH_REUSE_GRACE (01-auth §9). A longer window
// would give a thief who replays a stolen token that long without revoking anything.
const MaxRefreshReuseGrace = 5 * time.Minute

// Load builds the Config for mode, reading each variable through the helpers below.
//
// A malformed or non-positive value is not fatal on its own: its default is used and
// the problem recorded, so the returned error names every variable that needs fixing
// at once instead of one per restart. Missing required variables are collected the
// same way.
func Load(mode Mode) (Config, error) {
	var problems []string

	cfg := Config{
		ListenAddr:      stringVar("AUTH_LISTEN_ADDR", ":8080"),
		MetricsAddr:     stringVar("AUTH_METRICS_ADDR", ":9090"),
		DatabaseURL:     stringVar("AUTH_DATABASE_URL", ""),
		SigningKeyPath:  stringVar("AUTH_SIGNING_KEY_PATH", ""),
		Issuer:          stringVar("AUTH_ISSUER", "https://auth.otomo.internal"),
		Audience:        stringVar("AUTH_AUDIENCE", "otomo:player"),
		DBMaxConns:      intVar("AUTH_DB_MAX_CONNS", 8, &problems),
		AccessTokenTTL:  durVar("AUTH_ACCESS_TOKEN_TTL", 15*time.Minute, &problems),
		RefreshTokenTTL: durVar("AUTH_REFRESH_TOKEN_TTL", 720*time.Hour, &problems),
		ReadTimeout:     durVar("AUTH_READ_TIMEOUT", 10*time.Second, &problems),
		WriteTimeout:    durVar("AUTH_WRITE_TIMEOUT", 30*time.Second, &problems),
		IdleTimeout:     durVar("AUTH_IDLE_TIMEOUT", 120*time.Second, &problems),
		ShutdownTimeout: durVar("AUTH_SHUTDOWN_TIMEOUT", 15*time.Second, &problems),
		LogLevel:        levelVar("AUTH_LOG_LEVEL", slog.LevelInfo, &problems),

		DevicePepperFile:   stringVar("AUTH_DEVICE_PEPPER_FILE", ""),
		JWKSExportPath:     stringVar("AUTH_JWKS_EXPORT_PATH", ""),
		DeviceLegacyLookup: boolVar("AUTH_DEVICE_LEGACY_LOOKUP", true, &problems),

		RefreshReuseGrace: boundedDurVar("AUTH_REFRESH_REUSE_GRACE", 30*time.Second, MaxRefreshReuseGrace, &problems),

		CreateQuotaPerIPHour: nonNegIntVar("AUTH_CREATE_QUOTA_PER_IP_HOUR", 5, &problems),
		TrustedProxies:       prefixesVar("AUTH_TRUSTED_PROXIES", &problems),

		RefreshRetention:      retentionVar("AUTH_RETENTION_REFRESH_TOKENS", "AUTH_REFRESH_RETENTION", 168*time.Hour, &problems),
		LoginEventRetention:   retentionVar("AUTH_RETENTION_LOGIN_EVENTS", "AUTH_LOGIN_EVENT_RETENTION", 2160*time.Hour, &problems),
		CreateBudgetRetention: durVar("AUTH_RETENTION_CREATE_BUDGET", 2*time.Hour, &problems),
		ReaperInterval:        durVar("AUTH_REAPER_INTERVAL", time.Hour, &problems),

		Env:              stringVar("AUTH_ENV", EnvProduction),
		PrototypeEnabled: boolVar("AUTH_PROTOTYPE_ENABLED", false, &problems),

		SteamAppID:              stringVar("AUTH_STEAM_APP_ID", ""),
		SteamWebAPIKeyFile:      stringVar("AUTH_STEAM_WEBAPI_KEY_FILE", ""),
		SteamIdentity:           stringVar("AUTH_STEAM_IDENTITY", "otomo-auth"),
		SteamAPIURL:             stringVar("AUTH_STEAM_API_URL", DefaultSteamAPIURL),
		SteamTimeout:            boundedPosDurVar("AUTH_STEAM_TIMEOUT", 3*time.Second, MaxProviderTimeout, &problems),
		SteamTicketReplayWindow: durVar("AUTH_STEAM_TICKET_REPLAY_WINDOW", time.Hour, &problems),
		SteamRefuseVACBanned:    boolVar("AUTH_STEAM_REFUSE_VAC_BANNED", false, &problems),

		ProviderRatePerMinute: nonNegIntVar("AUTH_PROVIDER_RATE_PER_MINUTE", 300, &problems),
		ProviderRateBurst:     intOf(intVar("AUTH_PROVIDER_RATE_BURST", 60, &problems)),
		ValkeyURL:             strings.TrimSpace(os.Getenv("AUTH_VALKEY_URL")),

		InternalAddr:   stringVar("AUTH_INTERNAL_ADDR", ":8081"),
		SessionKeyFile: stringVar("AUTH_SESSION_KEY_FILE", ""),
	}
	problems = append(problems, providerURLProblem("AUTH_STEAM_API_URL", cfg.SteamAPIURL, cfg.Env)...)
	cfg.loadGoogle(&problems)
	cfg.loadApple(&problems)
	cfg.loadOAuthProviders(&problems)

	switch cfg.Env {
	case EnvDev, EnvStaging, EnvProduction:
	default:
		problems = append(problems, fmt.Sprintf("AUTH_ENV %q is not dev, staging or production", cfg.Env))
	}
	// The fixture provider logs anyone in with a fixed test credential, so it must be
	// impossible to turn on anywhere but a developer's machine.
	if mode == ModeServe && cfg.PrototypeEnabled && cfg.Env != EnvDev {
		problems = append(problems, fmt.Sprintf("AUTH_PROTOTYPE_ENABLED=true is refused with AUTH_ENV=%s; it is allowed only with AUTH_ENV=dev", cfg.Env))
	}

	if cfg.CreateBudgetRetention < 2*time.Hour {
		problems = append(problems, fmt.Sprintf("AUTH_RETENTION_CREATE_BUDGET %v must be at least 2h: the account-creation quota reads the current and the previous hour", cfg.CreateBudgetRetention))
	}

	if cfg.DatabaseURL == "" {
		problems = append(problems, "AUTH_DATABASE_URL is required")
	}
	if cfg.SigningKeyPath == "" && mode == ModeServe {
		problems = append(problems, "AUTH_SIGNING_KEY_PATH is required")
	}
	if cfg.DevicePepperFile == "" && mode == ModeServe {
		problems = append(problems, "AUTH_DEVICE_PEPPER_FILE is required")
	}

	if cfg.ValkeyURL != "" {
		if err := sharedlimit.ParseURL("AUTH_VALKEY_URL", cfg.ValkeyURL); err != nil {
			problems = append(problems, err.Error())
		}
	}

	gate, gateProblems := enforcer.SettingsFromEnv(os.Getenv)
	cfg.Gate = gate
	problems = append(problems, gateProblems...)

	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// stringVar returns the value of key, or def when it is unset or empty. Treating an
// empty value as unset means an environment variable set to "" cannot silently blank
// out a default.
func stringVar(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// intVar parses key as a positive int32, recording a problem and returning def when
// it is not. Zero and negative values are rejected: neither makes sense for a count
// of connections.
func intVar(key string, def int32, problems *[]string) int32 {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || n <= 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a positive integer", key, raw))
		return def
	}
	return int32(n)
}

// durVar parses key as a positive Go duration ("15m", "720h"), recording a problem
// and returning def when it is not. A zero or negative timeout is rejected rather
// than passed to net/http, where it would mean "no timeout" rather than "instant".
func durVar(key string, def time.Duration, problems *[]string) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a duration", key, raw))
		return def
	}
	if d <= 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q must be positive", key, raw))
		return def
	}
	return d
}

// retentionVar reads a retention period under its name and, for a deployment that has not
// renamed it yet, its older name. 0 means keep (no sweep). Both set to different values is
// a problem: one of them would be silently ignored.
func retentionVar(key, oldKey string, def time.Duration, problems *[]string) time.Duration {
	read := func(k string) (time.Duration, bool) {
		raw := os.Getenv(k)
		if raw == "" {
			return 0, false
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			*problems = append(*problems, fmt.Sprintf("%s %q is not a duration of 0 or more", k, raw))
			return 0, false
		}
		return d, true
	}
	v, ok := read(key)
	old, oldOK := read(oldKey)
	switch {
	case ok && oldOK && v != old:
		*problems = append(*problems, fmt.Sprintf("%s and %s are both set and differ; keep %s only", key, oldKey, key))
		return v
	case ok:
		return v
	case oldOK:
		return old
	}
	return def
}

// nonNegIntVar parses key as an int of 0 or more, recording a problem and returning def
// when it is not. It is for a limit where 0 means "off".
func nonNegIntVar(key string, def int, problems *[]string) int {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a whole number of 0 or more", key, raw))
		return def
	}
	return n
}

// prefixesVar parses key as a comma-separated list of CIDRs or bare addresses (a bare
// address is a /32 or /128), the form GATEWAY_TRUSTED_PROXIES takes. Empty entries are
// skipped; an entry that does not parse is a problem, never silently trusted.
func prefixesVar(key string, problems *[]string) []netip.Prefix {
	var out []netip.Prefix
	for _, entry := range strings.Split(os.Getenv(key), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			p, err := netip.ParsePrefix(entry)
			if err != nil {
				*problems = append(*problems, fmt.Sprintf("%s entry %q is not a CIDR", key, entry))
				continue
			}
			out = append(out, p.Masked())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			*problems = append(*problems, fmt.Sprintf("%s entry %q is not an address", key, entry))
			continue
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out
}

// boundedDurVar parses key as a duration from 0 to limit inclusive, recording a problem
// and returning def when it is not. It is for a setting where 0 means "off", which
// durVar would refuse.
func boundedDurVar(key string, def, limit time.Duration, problems *[]string) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a duration", key, raw))
		return def
	}
	if d < 0 || d > limit {
		*problems = append(*problems, fmt.Sprintf("%s %q must be between 0 and %v", key, raw, limit))
		return def
	}
	return d
}

// boundedPosDurVar is durVar with an upper bound.
func boundedPosDurVar(key string, def, limit time.Duration, problems *[]string) time.Duration {
	d := durVar(key, def, problems)
	if d > limit {
		*problems = append(*problems, fmt.Sprintf("%s %v must be at most %v", key, d, limit))
		return def
	}
	return d
}

func intOf(n int32) int { return int(n) }

// providerURLProblem refuses an external provider URL that is not https, except with
// AUTH_ENV=dev, where the tests point it at a local fake. A provider reached over plain
// HTTP could be answered by anything on the network (design/21 §3.3).
func providerURLProblem(key, raw, env string) []string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return []string{fmt.Sprintf("%s %q is not an http or https URL", key, raw)}
	}
	if u.Scheme != "https" && env != EnvDev {
		return []string{fmt.Sprintf("%s must be https outside AUTH_ENV=dev", key)}
	}
	return nil
}

// boolVar parses key with strconv.ParseBool, recording a problem and returning def
// when it does not parse. A typo in a security switch must not silently become false.
func boolVar(key string, def bool, problems *[]string) bool {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a boolean (true or false)", key, raw))
		return def
	}
	return b
}

// levelVar parses key as a slog level name, recording a problem and returning def
// when it is not. Go's own UnmarshalText defines the accepted spellings, so this
// accepts exactly what slog accepts and nothing extra.
func levelVar(key string, def slog.Level, problems *[]string) slog.Level {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(raw)); err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a log level (debug, info, warn, error)", key, raw))
		return def
	}
	return lvl
}
