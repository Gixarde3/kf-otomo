// Package config reads and validates the economy service's configuration from the environment.
//
// Load runs once per command and reports every problem at once rather than stopping at the first,
// so one start-up tells an operator everything wrong with a container's environment. Durations are
// Go duration strings ("30s", "5m") and the log level is a slog name (debug, info, warn, error).
//
// # Two identity domains, and why this service now has both
//
// Player routes take Auth-issued tokens. The staff surface under /api/admin/economy takes
// admin-auth's, because an operator granting currency by hand is staff, and a player must not be
// able to reach that route with a token of their own. Until this change economy deliberately had
// no staff domain at all — there was no admin route to protect. Adding the route adds the domain,
// and the two are configured separately so a deployment cannot half-wire one.
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

// Mode names the command a configuration is loaded for: only serve needs the keys, the identity
// domains and the listeners; migrate needs the database and nothing else.
type Mode string

const (
	ModeServe   Mode = "serve"   // long-running HTTP service
	ModeMigrate Mode = "migrate" // one-shot schema migration
)

// Config is the fully resolved configuration for one command.
type Config struct {
	ListenAddr   string // ECONOMY_LISTEN_ADDR: player and staff routes, forwarded by the gateways
	InternalAddr string // ECONOMY_INTERNAL_ADDR: /internal/economy/*, service key only
	MetricsAddr  string // ECONOMY_METRICS_ADDR: health, readiness, metrics and pprof

	DatabaseURL string // ECONOMY_DATABASE_URL
	DBMaxConns  int32  // ECONOMY_DB_MAX_CONNS

	// The player identity domain: Auth's JWKS, issuer and audience. Player routes accept nothing
	// else.
	PlayerJWKSURL  string // ECONOMY_PLAYER_JWKS_URL, for local development only
	PlayerJWKSFile string // ECONOMY_PLAYER_JWKS_FILE: the JWKS Auth exports
	PlayerIssuer   string // ECONOMY_PLAYER_ISSUER
	PlayerAudience string // ECONOMY_PLAYER_AUDIENCE

	// The staff identity domain: admin-auth's JWKS, issuer and audience, for /api/admin/economy.
	StaffJWKSURL  string // ECONOMY_STAFF_JWKS_URL, for local development only
	StaffJWKSFile string // ECONOMY_STAFF_JWKS_FILE: the JWKS admin-auth exports
	StaffIssuer   string // ECONOMY_STAFF_ISSUER
	StaffAudience string // ECONOMY_STAFF_AUDIENCE

	JWKSRefresh  time.Duration
	JWTClockSkew time.Duration

	// ServiceKeyPaths is ECONOMY_SERVICE_KEY_PATHS, "role=path": the key file each internal caller
	// presents. It holds one path for every role in servicekey.Roles and no others: an unknown
	// role, a role named twice or a role with no key refuses the start, so a typo cannot produce
	// a service that is ready and then 401s every caller.
	ServiceKeyPaths map[servicekey.Role]string

	// Rules is the regime loaded from the environment, for local development and tests. In a
	// deployment it is nil and the rules come from Config instead (see ConfigURL): the two are
	// mutually exclusive, because a service whose money rules can come from two places is one
	// whose balances an operator cannot explain. The same documents carry the entitlement kinds
	// the instance declares, so a kind is a rules change and a publish, not a deploy of code.
	Rules *rules.Set

	// ConfigURL is Config's internal listener (ECONOMY_CONFIG_URL). When it is set, the rules are
	// fetched from the channel bundle and hot-reloaded; when it is empty, Rules above is used.
	ConfigURL     string        // ECONOMY_CONFIG_URL
	ConfigChannel string        // ECONOMY_CONFIG_CHANNEL, default staging
	ConfigKeyPath string        // ECONOMY_CONFIG_KEY_PATH: the key config accepts from economy
	ConfigRefresh time.Duration // ECONOMY_CONFIG_REFRESH, default 60s

	// SessionURL and SessionKeyPath are how a mint asks identity whether a player exists: Session's
	// internal listener and session_economy.key, the key Session admits on its per-player read and
	// on nothing else. Required whenever the rules come from Config (a deployment), because without
	// them nothing would stop a row being recorded for an id no account holds; optional for a
	// developer's run on environment rules, where the check is skipped and start-up says so.
	SessionURL     string        // ECONOMY_SESSION_URL
	SessionKeyPath string        // ECONOMY_SESSION_KEY_PATH
	SessionTimeout time.Duration // ECONOMY_SESSION_TIMEOUT, default 2s

	ReconcileInterval time.Duration // ECONOMY_RECONCILE_INTERVAL

	// The minors' spending caps (design/41). MinorSpendCaps is ECONOMY_MINOR_SPEND_CAPS,
	// "currency=amount,..." in minor units; empty, the default, caps nothing and never asks Session
	// for an age state, which is the behaviour of a deployment that predates them. The window is
	// rolling. Setting caps requires ECONOMY_SESSION_URL and ECONOMY_SESSION_KEY_PATH.
	MinorSpendCaps   map[string]int64 // ECONOMY_MINOR_SPEND_CAPS
	MinorSpendWindow time.Duration    // ECONOMY_MINOR_SPEND_WINDOW, default 720h
	AgeUnknownCapped bool             // ECONOMY_AGE_UNKNOWN_CAPPED, default false
	AgeStateCacheTTL time.Duration    // ECONOMY_AGE_STATE_CACHE_TTL, default 30s

	// Payments is store purchase verification and web payments (design/47; payments.go).
	Payments Payments

	// Retention (design/41; README "Player data"). Each is how long a row is kept before the sweep
	// deletes it; zero keeps it. The sweep runs every RetentionInterval on one copy at a time.
	Retention         Retention
	RetentionInterval time.Duration // ECONOMY_RETENTION_INTERVAL, default 1h

	// HookSecretsDir is where the keys the economy.hooks bindings sign with live: one file per
	// secret name, holding at least 32 bytes (design/44 §3). Empty means no hook can be signed, so
	// every bound hook fails and its on_error decides; start-up warns when bindings exist.
	HookSecretsDir string // ECONOMY_HOOK_SECRETS_DIR

	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        slog.Level
}

// RulesFromConfig reports whether the rules are fetched from Config rather than the environment.
func (c Config) RulesFromConfig() bool { return c.ConfigURL != "" }

// Load builds the Config for mode. A malformed value is not fatal on its own: its default is used
// and the problem recorded, so the returned error names every variable that needs fixing at once.
func Load(mode Mode) (Config, error) {
	var problems []string

	cfg := Config{
		ListenAddr:   stringVar("ECONOMY_LISTEN_ADDR", ":8080"),
		InternalAddr: stringVar("ECONOMY_INTERNAL_ADDR", ":8081"),
		MetricsAddr:  stringVar("ECONOMY_METRICS_ADDR", ":9090"),
		DatabaseURL:  stringVar("ECONOMY_DATABASE_URL", ""),
		DBMaxConns:   intVar("ECONOMY_DB_MAX_CONNS", 8, &problems),

		PlayerJWKSURL:  stringVar("ECONOMY_PLAYER_JWKS_URL", ""),
		PlayerJWKSFile: stringVar("ECONOMY_PLAYER_JWKS_FILE", ""),
		PlayerIssuer:   stringVar("ECONOMY_PLAYER_ISSUER", ""),
		PlayerAudience: stringVar("ECONOMY_PLAYER_AUDIENCE", ""),

		StaffJWKSURL:  stringVar("ECONOMY_STAFF_JWKS_URL", ""),
		StaffJWKSFile: stringVar("ECONOMY_STAFF_JWKS_FILE", ""),
		StaffIssuer:   stringVar("ECONOMY_STAFF_ISSUER", ""),
		StaffAudience: stringVar("ECONOMY_STAFF_AUDIENCE", ""),

		JWKSRefresh:  durVar("ECONOMY_JWKS_REFRESH", 30*time.Second, &problems),
		JWTClockSkew: skewVar("ECONOMY_JWT_CLOCK_SKEW", 30*time.Second, &problems),

		ConfigURL:     strings.TrimRight(stringVar("ECONOMY_CONFIG_URL", ""), "/"),
		ConfigChannel: stringVar("ECONOMY_CONFIG_CHANNEL", "staging"),
		ConfigKeyPath: stringVar("ECONOMY_CONFIG_KEY_PATH", ""),
		ConfigRefresh: durVar("ECONOMY_CONFIG_REFRESH", 60*time.Second, &problems),

		SessionURL:     strings.TrimRight(stringVar("ECONOMY_SESSION_URL", ""), "/"),
		SessionKeyPath: stringVar("ECONOMY_SESSION_KEY_PATH", ""),
		SessionTimeout: durVar("ECONOMY_SESSION_TIMEOUT", 2*time.Second, &problems),
		HookSecretsDir: stringVar("ECONOMY_HOOK_SECRETS_DIR", ""),

		ReconcileInterval: durVar("ECONOMY_RECONCILE_INTERVAL", 24*time.Hour, &problems),

		MinorSpendWindow: durVar("ECONOMY_MINOR_SPEND_WINDOW", 720*time.Hour, &problems),
		AgeUnknownCapped: boolVar("ECONOMY_AGE_UNKNOWN_CAPPED", false, &problems),
		AgeStateCacheTTL: durVar("ECONOMY_AGE_STATE_CACHE_TTL", 30*time.Second, &problems),

		Retention: Retention{
			Idempotency:  retentionVar("ECONOMY_RETENTION_IDEMPOTENCY", 8760*time.Hour, &problems),
			Budgets:      retentionVar("ECONOMY_RETENTION_BUDGETS", 2160*time.Hour, &problems),
			MatchRecords: retentionVar("ECONOMY_RETENTION_MATCH_RECORDS", 8760*time.Hour, &problems),
		},
		RetentionInterval: durVar("ECONOMY_RETENTION_INTERVAL", time.Hour, &problems),

		ReadTimeout:     durVar("ECONOMY_READ_TIMEOUT", 10*time.Second, &problems),
		WriteTimeout:    durVar("ECONOMY_WRITE_TIMEOUT", 30*time.Second, &problems),
		IdleTimeout:     durVar("ECONOMY_IDLE_TIMEOUT", 120*time.Second, &problems),
		ShutdownTimeout: durVar("ECONOMY_SHUTDOWN_TIMEOUT", 15*time.Second, &problems),
		LogLevel:        levelVar("ECONOMY_LOG_LEVEL", slog.LevelInfo, &problems),
	}

	if cfg.DatabaseURL == "" {
		problems = append(problems, "ECONOMY_DATABASE_URL is required")
	}

	// The rules are needed by serve and by nothing else: migrate applies the schema, and a
	// migration that required the value rules could not run before Config had published a
	// release — which is exactly the order a fresh deployment comes up in.
	// Every one of the five counts: a leftover ECONOMY_ITEMS, ECONOMY_BUDGET_CEILINGS or
	// ECONOMY_ENTITLEMENTS beside a config address is a service whose rules nobody can predict,
	// and "three of the five are ignored" is worse than "the deployment does not start".
	var leftovers []string
	for _, key := range []string{"ECONOMY_CURRENCIES", "ECONOMY_ITEMS", "ECONOMY_REWARD_CLASSES", "ECONOMY_BUDGET_CEILINGS", "ECONOMY_ENTITLEMENTS"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			leftovers = append(leftovers, key)
		}
	}
	envRules := len(leftovers) > 0
	switch {
	case mode != ModeServe:
		// Nothing to load; a migrate container carries no rules and no config address.
	case cfg.ConfigURL != "" && envRules:
		problems = append(problems, fmt.Sprintf(
			"set ECONOMY_CONFIG_URL or the rule variables, not both: %s is set as well, and the rules come from one place",
			strings.Join(leftovers, ", ")))
	case cfg.ConfigURL != "":
		if cfg.ConfigKeyPath == "" {
			problems = append(problems, "ECONOMY_CONFIG_KEY_PATH is required when ECONOMY_CONFIG_URL is set: the bundle route admits a service key, and this service needs its own")
		}
		if cfg.ConfigChannel == "" {
			problems = append(problems, "ECONOMY_CONFIG_CHANNEL is required when ECONOMY_CONFIG_URL is set")
		}
		if parsed, err := url.Parse(cfg.ConfigURL); err != nil || parsed.Scheme == "" || parsed.Host == "" {
			problems = append(problems, fmt.Sprintf("ECONOMY_CONFIG_URL %q is not an absolute URL", cfg.ConfigURL))
		}
	default:
		loaded, err := rules.LoadEnvWithEntitlements(
			stringVar("ECONOMY_CURRENCIES", ""),
			stringVar("ECONOMY_ITEMS", ""),
			stringVar("ECONOMY_REWARD_CLASSES", ""),
			stringVar("ECONOMY_BUDGET_CEILINGS", ""),
			stringVar("ECONOMY_ENTITLEMENTS", ""),
		)
		if err != nil {
			problems = append(problems, err.Error())
		}
		cfg.Rules = loaded
	}

	if mode == ModeServe {
		paths, err := parseKeyPaths(os.Getenv("ECONOMY_SERVICE_KEY_PATHS"))
		switch {
		case err != nil:
			problems = append(problems, err.Error())
		case len(paths) == 0:
			problems = append(problems, fmt.Sprintf(
				"ECONOMY_SERVICE_KEY_PATHS is required (one key per internal caller: %s)", roleList(servicekey.Roles)))
		}
		cfg.ServiceKeyPaths = paths

		if cfg.SessionURL != "" || cfg.SessionKeyPath != "" || cfg.RulesFromConfig() {
			if cfg.SessionURL == "" || cfg.SessionKeyPath == "" {
				problems = append(problems, "ECONOMY_SESSION_URL and ECONOMY_SESSION_KEY_PATH are required together: a mint verifies the player with Session, and a service that cannot would record rewards for ids no account holds")
			} else if parsed, err := url.Parse(cfg.SessionURL); err != nil || parsed.Scheme == "" || parsed.Host == "" {
				problems = append(problems, fmt.Sprintf("ECONOMY_SESSION_URL %q is not an absolute URL", cfg.SessionURL))
			}
		}

		// A match report is replayed from its idempotency row; with the row gone and the match
		// claim still there, the same report would pay again. So the replay records outlive the
		// match records.
		if r := cfg.Retention; r.MatchRecords > 0 && r.Idempotency > 0 && r.Idempotency < r.MatchRecords {
			problems = append(problems, fmt.Sprintf(
				"ECONOMY_RETENTION_IDEMPOTENCY (%s) must be 0 or at least ECONOMY_RETENTION_MATCH_RECORDS (%s): a match report replayed after its idempotency row is gone would pay again",
				r.Idempotency, r.MatchRecords))
		}
		if r := cfg.Retention; r.Idempotency > 0 && r.MatchRecords == 0 {
			problems = append(problems, "ECONOMY_RETENTION_IDEMPOTENCY must be 0 when ECONOMY_RETENTION_MATCH_RECORDS is 0: match claims kept for ever need their replay records kept for ever")
		}

		cfg.Payments = loadPayments(&problems)
		if cfg.Payments.MinorPurchaseCap > 0 && (cfg.SessionURL == "" || cfg.SessionKeyPath == "") {
			problems = append(problems, "ECONOMY_MINOR_PURCHASE_CAP needs ECONOMY_SESSION_URL and ECONOMY_SESSION_KEY_PATH: a cap is checked against the player's age state, which Session holds")
		}

		caps, err := parseSpendCaps(os.Getenv("ECONOMY_MINOR_SPEND_CAPS"))
		if err != nil {
			problems = append(problems, err.Error())
		}
		cfg.MinorSpendCaps = caps
		if len(caps) > 0 && (cfg.SessionURL == "" || cfg.SessionKeyPath == "") {
			problems = append(problems, "ECONOMY_MINOR_SPEND_CAPS needs ECONOMY_SESSION_URL and ECONOMY_SESSION_KEY_PATH: a cap is checked against the player's age state, which Session holds")
		}

		problems = append(problems, jwksPair("player", cfg.PlayerJWKSFile, cfg.PlayerJWKSURL, &cfg.PlayerIssuer, &cfg.PlayerAudience)...)
		problems = append(problems, jwksPair("staff", cfg.StaffJWKSFile, cfg.StaffJWKSURL, &cfg.StaffIssuer, &cfg.StaffAudience)...)

		if cfg.InternalAddr == cfg.ListenAddr || cfg.InternalAddr == cfg.MetricsAddr || cfg.ListenAddr == cfg.MetricsAddr {
			problems = append(problems, fmt.Sprintf(
				"the three listeners must be distinct: ECONOMY_LISTEN_ADDR %q, ECONOMY_INTERNAL_ADDR %q, ECONOMY_METRICS_ADDR %q",
				cfg.ListenAddr, cfg.InternalAddr, cfg.MetricsAddr))
		}
	}

	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// jwksPair checks one identity domain: exactly one key source, an absolute URL when that is the
// source, and the issuer and audience named. It reports every problem with `domain` in the
// message, so one start-up says which of the two domains is misconfigured.
func jwksPair(domain, file, uri string, issuer, audience *string) []string {
	var problems []string
	switch {
	case file == "" && uri == "":
		problems = append(problems, fmt.Sprintf("ECONOMY_%s_JWKS_FILE is required (ECONOMY_%s_JWKS_URL instead, for local development only)",
			strings.ToUpper(domain), strings.ToUpper(domain)))
	case file != "" && uri != "":
		problems = append(problems, fmt.Sprintf("set ECONOMY_%s_JWKS_FILE or ECONOMY_%s_JWKS_URL, not both",
			strings.ToUpper(domain), strings.ToUpper(domain)))
	}
	if uri != "" {
		if parsed, err := url.Parse(uri); err != nil || parsed.Scheme == "" || parsed.Host == "" {
			problems = append(problems, fmt.Sprintf("ECONOMY_%s_JWKS_URL %q is not an absolute URL", strings.ToUpper(domain), uri))
		}
	}
	if *issuer == "" {
		problems = append(problems, fmt.Sprintf("ECONOMY_%s_ISSUER is required", strings.ToUpper(domain)))
	}
	if *audience == "" {
		problems = append(problems, fmt.Sprintf("ECONOMY_%s_AUDIENCE is required", strings.ToUpper(domain)))
	}
	return problems
}

// parseKeyPaths parses "role=path,role=path" into one key file per role the service knows
// (servicekey.Roles). An empty value is an empty map, which Load reports as required. Otherwise
// every entry must name a known role with a path, no role may be named twice, and every role must
// be present: an unknown role is a typo that would leave the service ready and refusing every
// caller, and a role without a key is a caller that can never authenticate. All problems are
// reported at once.
func parseKeyPaths(raw string) (map[servicekey.Role]string, error) {
	out := map[servicekey.Role]string{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	var bad []string
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		name, path, ok := strings.Cut(entry, "=")
		name, path = strings.TrimSpace(name), strings.TrimSpace(path)
		if !ok || name == "" || path == "" {
			bad = append(bad, fmt.Sprintf("%q is not role=path", entry))
			continue
		}
		role, known := roleNamed(name)
		if !known {
			bad = append(bad, fmt.Sprintf("unknown role %q (accepted roles: %s)", name, roleList(servicekey.Roles)))
			continue
		}
		if _, dup := out[role]; dup {
			bad = append(bad, fmt.Sprintf("role %q is named twice", name))
			continue
		}
		out[role] = path
	}
	var missing []servicekey.Role
	for _, role := range servicekey.Roles {
		if _, present := out[role]; !present {
			missing = append(missing, role)
		}
	}
	if len(missing) > 0 {
		bad = append(bad, fmt.Sprintf("missing a key for %s (the internal listener admits %s)",
			roleList(missing), roleList(servicekey.Roles)))
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return nil, fmt.Errorf("ECONOMY_SERVICE_KEY_PATHS: %s", strings.Join(bad, ", "))
	}
	return out, nil
}

// roleNamed returns the role spelled name, if the service knows it. The lookup goes through
// servicekey's list rather than a switch of literals, so the accepted set has one definition and
// cannot drift from the roles the routes enforce.
func roleNamed(name string) (servicekey.Role, bool) {
	for _, role := range servicekey.Roles {
		if string(role) == name {
			return role, true
		}
	}
	return "", false
}

// roleList renders roles as "gameserver", keeping the order given.
func roleList(roles []servicekey.Role) string {
	names := make([]string, len(roles))
	for i, role := range roles {
		names[i] = string(role)
	}
	return strings.Join(names, ", ")
}

// stringVar returns the value of key, or def when it is unset or empty.
func stringVar(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// intVar parses key as a positive int32, recording a problem and returning def when it is not.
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

// durVar parses key as a positive Go duration, recording a problem and returning def when it is
// not.
func durVar(key string, def time.Duration, problems *[]string) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a positive duration", key, raw))
		return def
	}
	return d
}

// skewVar is durVar for ECONOMY_JWT_CLOCK_SKEW, with the one difference that zero is a legitimate
// value: a deployment that does not want leeway says so.
func skewVar(key string, def time.Duration, problems *[]string) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a non-negative duration", key, raw))
		return def
	}
	return d
}

// levelVar parses key as a slog level name, recording a problem and returning def when it is not.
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
