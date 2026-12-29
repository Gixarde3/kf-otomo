// Package config reads and validates the ops service's configuration from the
// environment.
//
// Load runs once per command and reports every problem at once rather than stopping at
// the first, so one start-up tells an operator everything wrong with a container's
// environment. Durations are Go duration strings ("30s", "5m") and the log level is a
// slog name (debug, info, warn, error).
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

	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
)

// Mode names the command a configuration is loaded for: only serve needs the service
// keys and listeners.
type Mode string

const (
	ModeServe   Mode = "serve"   // long-running HTTP service
	ModeMigrate Mode = "migrate" // one-shot schema migration
)

// Config is the fully resolved configuration for one command.
type Config struct {
	ListenAddr   string // OPS_LISTEN_ADDR: public listener, no routes in M2
	InternalAddr string // OPS_INTERNAL_ADDR: the snapshot (and, later, the admin API)
	MetricsAddr  string // OPS_METRICS_ADDR: health, readiness, metrics and pprof

	DatabaseURL string // OPS_DATABASE_URL
	DBMaxConns  int32  // OPS_DB_MAX_CONNS

	// ServiceKeyPaths is OPS_SERVICE_KEY_PATHS, "role=path,role=path": the key file each
	// enforcer that reads the snapshot presents (02-ops-gates R4, R62). It holds one path
	// for every role in servicekey.SnapshotRoles, and optionally one for a role in
	// servicekey.OptionalSnapshotRoles: an unknown role, a role named twice or a required
	// role with no key refuses the start, so a typo cannot produce a service that is ready
	// and then 401s every caller.
	ServiceKeyPaths map[servicekey.Role]string

	// AdminKeyPaths is OPS_ADMIN_KEY_PATHS, the same form, for the maintenance API:
	// one key per role in servicekey.MaintenanceRoles (viewer, live_ops, admin). It is
	// optional, and an empty value disables the admin API rather than the service: the
	// routes stay registered behind a key set that admits nothing, so a deployment
	// that has not been given the keys refuses every admin call instead of failing to
	// start (§15: ops must stay up for the enforcers even when the console cannot
	// reach it).
	AdminKeyPaths map[servicekey.Role]string

	// RequirePreconditions is OPS_ADMIN_REQUIRE_PRECONDITIONS (default false). When
	// true, a maintenance PUT must carry If-Match (R48, 428 without it) and a write
	// that closes more must carry the preview_id of a preview (R52). When false, both
	// are checked whenever they are sent, so a console that does not send them yet
	// keeps working.
	RequirePreconditions bool

	// Not used until the routes that need them land (decision G7): the admin API
	// verifies staff tokens. Parsed now so a typo shows up early.
	StaffJWKSURL  string // OPS_STAFF_JWKS_URL
	StaffIssuer   string // OPS_STAFF_ISSUER
	StaffAudience string // OPS_STAFF_AUDIENCE

	// The reconciler reads each channel's update policy from Patch. An empty
	// OPS_PATCH_KEY_PATH leaves it off, and the update cache keeps what it holds.
	PatchURL          string        // OPS_PATCH_URL
	PatchKeyPath      string        // OPS_PATCH_KEY_PATH
	ReconcileInterval time.Duration // OPS_RECONCILE_INTERVAL
	RetryBackoffMax   time.Duration // OPS_RETRY_BACKOFF_MAX

	// EnforcerRefresh is OPS_ENFORCER_REFRESH, the GATE_SNAPSHOT_REFRESH the enforcers run
	// with. It only feeds the status route's expected_apply_seconds hint; nothing is
	// enforced with it.
	EnforcerRefresh time.Duration

	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        slog.Level
}

// Load builds the Config for mode. A malformed value is not fatal on its own: its
// default is used and the problem recorded, so the returned error names every variable
// that needs fixing at once.
func Load(mode Mode) (Config, error) {
	var problems []string

	cfg := Config{
		ListenAddr:   stringVar("OPS_LISTEN_ADDR", ":8080"),
		InternalAddr: stringVar("OPS_INTERNAL_ADDR", ":8081"),
		MetricsAddr:  stringVar("OPS_METRICS_ADDR", ":9090"),
		DatabaseURL:  stringVar("OPS_DATABASE_URL", ""),
		DBMaxConns:   intVar("OPS_DB_MAX_CONNS", 4, &problems),

		StaffJWKSURL:      stringVar("OPS_STAFF_JWKS_URL", ""),
		StaffIssuer:       stringVar("OPS_STAFF_ISSUER", ""),
		StaffAudience:     stringVar("OPS_STAFF_AUDIENCE", ""),
		PatchURL:          stringVar("OPS_PATCH_URL", "http://patch:8081"),
		PatchKeyPath:      stringVar("OPS_PATCH_KEY_PATH", ""),
		ReconcileInterval: durVar("OPS_RECONCILE_INTERVAL", 30*time.Second, &problems),
		RetryBackoffMax:   durVar("OPS_RETRY_BACKOFF_MAX", 30*time.Second, &problems),
		EnforcerRefresh:   durVar("OPS_ENFORCER_REFRESH", 30*time.Second, &problems),

		ReadTimeout:     durVar("OPS_READ_TIMEOUT", 10*time.Second, &problems),
		WriteTimeout:    durVar("OPS_WRITE_TIMEOUT", 30*time.Second, &problems),
		IdleTimeout:     durVar("OPS_IDLE_TIMEOUT", 120*time.Second, &problems),
		ShutdownTimeout: durVar("OPS_SHUTDOWN_TIMEOUT", 15*time.Second, &problems),
		LogLevel:        levelVar("OPS_LOG_LEVEL", slog.LevelInfo, &problems),
	}

	if cfg.DatabaseURL == "" {
		problems = append(problems, "OPS_DATABASE_URL is required")
	}

	if mode == ModeServe {
		paths, err := parseKeyPaths(os.Getenv("OPS_SERVICE_KEY_PATHS"))
		switch {
		case err != nil:
			problems = append(problems, err.Error())
		case len(paths) == 0:
			problems = append(problems, fmt.Sprintf(
				"OPS_SERVICE_KEY_PATHS is required (one key per role the snapshot admits: %s)",
				roleList(servicekey.SnapshotRoles)))
		}
		cfg.ServiceKeyPaths = paths

		adminPaths, err := parseAdminKeyPaths(os.Getenv("OPS_ADMIN_KEY_PATHS"))
		if err != nil {
			problems = append(problems, err.Error())
		}
		cfg.AdminKeyPaths = adminPaths

		if raw := strings.TrimSpace(os.Getenv("OPS_ADMIN_REQUIRE_PRECONDITIONS")); raw != "" {
			require, err := strconv.ParseBool(raw)
			if err != nil {
				problems = append(problems, fmt.Sprintf("OPS_ADMIN_REQUIRE_PRECONDITIONS %q is not a boolean", raw))
			}
			cfg.RequirePreconditions = require
		}

		for _, d := range []struct {
			key   string
			value time.Duration
		}{{"OPS_RECONCILE_INTERVAL", cfg.ReconcileInterval}, {"OPS_RETRY_BACKOFF_MAX", cfg.RetryBackoffMax}, {"OPS_ENFORCER_REFRESH", cfg.EnforcerRefresh}} {
			if d.value <= 0 {
				problems = append(problems, fmt.Sprintf("%s must be above zero", d.key))
			}
		}

		addrs := map[string]string{
			"OPS_LISTEN_ADDR": cfg.ListenAddr, "OPS_INTERNAL_ADDR": cfg.InternalAddr, "OPS_METRICS_ADDR": cfg.MetricsAddr,
		}
		if cfg.InternalAddr == cfg.ListenAddr || cfg.InternalAddr == cfg.MetricsAddr || cfg.ListenAddr == cfg.MetricsAddr {
			problems = append(problems, fmt.Sprintf("the three listeners must be distinct: %v", addrs))
		}
		for _, u := range []struct{ key, value string }{
			{"OPS_STAFF_JWKS_URL", cfg.StaffJWKSURL},
			{"OPS_PATCH_URL", cfg.PatchURL},
		} {
			if u.value == "" {
				continue
			}
			if parsed, err := url.Parse(u.value); err != nil || parsed.Scheme == "" || parsed.Host == "" {
				problems = append(problems, fmt.Sprintf("%s %q is not an absolute URL", u.key, u.value))
			}
		}
	}

	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// parseKeyPaths parses OPS_SERVICE_KEY_PATHS into one key file per role the snapshot
// requires (servicekey.SnapshotRoles), plus any optional reader the deployment keys
// (servicekey.OptionalSnapshotRoles).
func parseKeyPaths(raw string) (map[servicekey.Role]string, error) {
	return parseRoleKeys("OPS_SERVICE_KEY_PATHS", raw, servicekey.SnapshotRoles,
		servicekey.OptionalSnapshotRoles, "snapshot")
}

// parseAdminKeyPaths parses OPS_ADMIN_KEY_PATHS into one key file per role the
// maintenance API admits (servicekey.MaintenanceRoles). Empty is valid: the admin API
// is then configured with no key that can open it, which refuses every caller.
func parseAdminKeyPaths(raw string) (map[servicekey.Role]string, error) {
	return parseRoleKeys("OPS_ADMIN_KEY_PATHS", raw, servicekey.MaintenanceRoles, nil, "admin API")
}

// parseRoleKeys parses "role=path,role=path" against the roles a route family admits.
// An empty value is an empty map, which the caller decides the meaning of. Otherwise
// every entry must name a role in roles with a path, no role may be named twice, and
// every role in roles must be present; a role in optional may be named or left out: an
// unknown role is a typo that would leave the service ready and refusing every caller,
// and a required role without a key is a caller that can never authenticate. All
// problems are reported at once.
func parseRoleKeys(variable, raw string, roles, optional []servicekey.Role, family string) (map[servicekey.Role]string, error) {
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
		accepted := append(append([]servicekey.Role{}, roles...), optional...)
		role, known := roleNamed(accepted, name)
		if !known {
			bad = append(bad, fmt.Sprintf("unknown role %q (accepted roles: %s)", name, roleList(accepted)))
			continue
		}
		if _, dup := out[role]; dup {
			bad = append(bad, fmt.Sprintf("role %q is named twice", name))
			continue
		}
		out[role] = path
	}
	var missing []servicekey.Role
	for _, role := range roles {
		if _, present := out[role]; !present {
			missing = append(missing, role)
		}
	}
	if len(missing) > 0 {
		bad = append(bad, fmt.Sprintf("missing a key for %s (the %s admits %s)",
			roleList(missing), family, roleList(roles)))
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return nil, fmt.Errorf("%s: %s", variable, strings.Join(bad, ", "))
	}
	return out, nil
}

// roleNamed returns the role spelled name, if roles holds it. The lookup goes through
// the role lists rather than a switch of literals, so the accepted set has one
// definition and cannot drift from the roles the routes enforce.
func roleNamed(roles []servicekey.Role, name string) (servicekey.Role, bool) {
	for _, role := range roles {
		if string(role) == name {
			return role, true
		}
	}
	return "", false
}

// roleList renders roles as "gateway, auth, session", keeping the order given.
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

// intVar parses key as a positive int32, recording a problem and returning def when it
// is not.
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

// durVar parses key as a positive Go duration, recording a problem and returning def
// when it is not.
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

// levelVar parses key as a slog level name, recording a problem and returning def when
// it is not.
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
