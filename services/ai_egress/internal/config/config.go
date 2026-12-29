// Package config reads the AI egress service's configuration from the environment and reports every
// problem at once.
//
// The service is off by default twice over: AI_EGRESS_ENABLED is false unless set, and the policy
// file (AI_EGRESS_POLICY_FILE) turns no feature on unless it says so. The provider keys are files,
// read once at start-up, and this is the only container that mounts them (design/45 §3).
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Mode names the command a configuration is loaded for.
type Mode string

const (
	ModeServe   Mode = "serve"
	ModeMigrate Mode = "migrate"
)

// Provider is one key owner's provider settings (AI_EGRESS_DEPLOYMENT_* or AI_EGRESS_TEAM_*).
type Provider struct {
	Kind           string // ..._PROVIDER: none, anthropic, gemini, http, openai
	URL            string // ..._URL: base URL override, or the http/openai endpoint
	KeyFile        string // ..._KEY_FILE
	ResponseFormat string // ..._RESPONSE_FORMAT (openai only)
}

// Config is the resolved configuration.
type Config struct {
	ListenAddr   string // AI_EGRESS_LISTEN_ADDR: staff routes, forwarded by gateway_dev
	InternalAddr string // AI_EGRESS_INTERNAL_ADDR: service routes (chat), with service keys
	MetricsAddr  string // AI_EGRESS_METRICS_ADDR

	DatabaseURL string // AI_EGRESS_DATABASE_URL
	DBMaxConns  int32  // AI_EGRESS_DB_MAX_CONNS

	StaffJWKSURL  string
	StaffJWKSFile string
	StaffIssuer   string
	StaffAudience string
	JWKSRefresh   time.Duration
	JWTClockSkew  time.Duration

	// ChatKeyFile is the key chat presents on the internal listener (ai_chat.key).
	ChatKeyFile string // AI_EGRESS_CHAT_KEY_FILE

	// Enabled is the master switch. False: every call is refused before any check.
	Enabled    bool   // AI_EGRESS_ENABLED
	PolicyFile string // AI_EGRESS_POLICY_FILE
	Deployment Provider
	Team       Provider
	Timeout    time.Duration // AI_EGRESS_PROVIDER_TIMEOUT: one provider call

	// Retention (design/41 §6): the usage record and the daily budget rows name staff members
	// (a team-key call's caller), so they are kept for RetentionUsage and swept every
	// RetentionSweep; 0 keeps them.
	RetentionUsage time.Duration // AI_EGRESS_RETENTION_USAGE
	RetentionSweep time.Duration // AI_EGRESS_RETENTION_SWEEP_INTERVAL

	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        slog.Level
}

type env struct{ problems *[]string }

func (e env) str(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return strings.TrimSpace(v)
	}
	return def
}

func (e env) integer(key string, def, lo, hi int) int {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		*e.problems = append(*e.problems, fmt.Sprintf("%s must be an integer from %d to %d", key, lo, hi))
		return def
	}
	return n
}

func (e env) dur(key string, def time.Duration) time.Duration {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		*e.problems = append(*e.problems, fmt.Sprintf("%s must be a positive duration", key))
		return def
	}
	return d
}

// keep is a retention period: a duration, where 0 means keep.
func (e env) keep(key string, def time.Duration) time.Duration {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	if raw == "0" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		*e.problems = append(*e.problems, fmt.Sprintf("%s must be a duration, or 0 to keep", key))
		return def
	}
	return d
}

func (e env) boolean(key string, def bool) bool {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		*e.problems = append(*e.problems, fmt.Sprintf("%s must be true or false", key))
		return def
	}
	return b
}

func (e env) level(key string, def slog.Level) slog.Level {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(raw)); err != nil {
		*e.problems = append(*e.problems, fmt.Sprintf("%s must be debug, info, warn or error", key))
		return def
	}
	return l
}

func (e env) provider(prefix string) Provider {
	return Provider{
		Kind:           e.str(prefix+"_PROVIDER", "none"),
		URL:            e.str(prefix+"_URL", ""),
		KeyFile:        e.str(prefix+"_KEY_FILE", ""),
		ResponseFormat: e.str(prefix+"_RESPONSE_FORMAT", ""),
	}
}

// Load builds the Config for mode.
func Load(mode Mode) (Config, error) {
	var problems []string
	e := env{&problems}
	cfg := Config{
		ListenAddr:    e.str("AI_EGRESS_LISTEN_ADDR", ":8080"),
		InternalAddr:  e.str("AI_EGRESS_INTERNAL_ADDR", ":8081"),
		MetricsAddr:   e.str("AI_EGRESS_METRICS_ADDR", ":9090"),
		DatabaseURL:   e.str("AI_EGRESS_DATABASE_URL", ""),
		DBMaxConns:    int32(e.integer("AI_EGRESS_DB_MAX_CONNS", 4, 1, 100)),
		StaffJWKSURL:  e.str("AI_EGRESS_STAFF_JWKS_URL", ""),
		StaffJWKSFile: e.str("AI_EGRESS_STAFF_JWKS_FILE", ""),
		StaffIssuer:   e.str("AI_EGRESS_STAFF_ISSUER", "https://admin-auth.otomo.internal"),
		StaffAudience: e.str("AI_EGRESS_STAFF_AUDIENCE", "otomo:staff"),
		JWKSRefresh:   e.dur("AI_EGRESS_JWKS_REFRESH", 5*time.Minute),
		JWTClockSkew:  e.dur("AI_EGRESS_JWT_CLOCK_SKEW", 30*time.Second),
		ChatKeyFile:   e.str("AI_EGRESS_CHAT_KEY_FILE", ""),
		Enabled:       e.boolean("AI_EGRESS_ENABLED", false),
		PolicyFile:    e.str("AI_EGRESS_POLICY_FILE", ""),
		Deployment:    e.provider("AI_EGRESS_DEPLOYMENT"),
		Team:          e.provider("AI_EGRESS_TEAM"),
		Timeout:       e.dur("AI_EGRESS_PROVIDER_TIMEOUT", 30*time.Second),

		RetentionUsage: e.keep("AI_EGRESS_RETENTION_USAGE", 90*24*time.Hour),
		RetentionSweep: e.dur("AI_EGRESS_RETENTION_SWEEP_INTERVAL", time.Hour),

		ReadTimeout:     e.dur("AI_EGRESS_READ_TIMEOUT", 10*time.Second),
		WriteTimeout:    e.dur("AI_EGRESS_WRITE_TIMEOUT", 90*time.Second),
		IdleTimeout:     e.dur("AI_EGRESS_IDLE_TIMEOUT", 120*time.Second),
		ShutdownTimeout: e.dur("AI_EGRESS_SHUTDOWN_TIMEOUT", 15*time.Second),
		LogLevel:        e.level("AI_EGRESS_LOG_LEVEL", slog.LevelInfo),
	}
	if cfg.DatabaseURL == "" {
		problems = append(problems, "AI_EGRESS_DATABASE_URL is required")
	}
	if mode == ModeServe {
		switch {
		case cfg.StaffJWKSFile == "" && cfg.StaffJWKSURL == "":
			problems = append(problems, "AI_EGRESS_STAFF_JWKS_URL is required (or AI_EGRESS_STAFF_JWKS_FILE)")
		case cfg.StaffJWKSFile != "" && cfg.StaffJWKSURL != "":
			problems = append(problems, "set AI_EGRESS_STAFF_JWKS_FILE or AI_EGRESS_STAFF_JWKS_URL, not both")
		}
		if cfg.StaffJWKSURL != "" {
			if u, err := url.Parse(cfg.StaffJWKSURL); err != nil || u.Scheme == "" || u.Host == "" {
				problems = append(problems, "AI_EGRESS_STAFF_JWKS_URL is not an absolute URL")
			}
		}
		for _, p := range []struct {
			name string
			p    Provider
		}{{"AI_EGRESS_DEPLOYMENT", cfg.Deployment}, {"AI_EGRESS_TEAM", cfg.Team}} {
			switch p.p.Kind {
			case "none":
			case "anthropic", "gemini":
				if p.p.KeyFile == "" {
					problems = append(problems, p.name+"_KEY_FILE is required for the "+p.p.Kind+" provider")
				}
			case "http", "openai":
				if u, err := url.Parse(p.p.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					problems = append(problems, p.name+"_URL must be the "+p.p.Kind+" provider's http(s) endpoint")
				}
			default:
				problems = append(problems, fmt.Sprintf("%s_PROVIDER %q is not none, anthropic, gemini, http or openai", p.name, p.p.Kind))
			}
		}
		addrs := map[string]string{}
		for name, a := range map[string]string{"AI_EGRESS_LISTEN_ADDR": cfg.ListenAddr, "AI_EGRESS_INTERNAL_ADDR": cfg.InternalAddr, "AI_EGRESS_METRICS_ADDR": cfg.MetricsAddr} {
			if other, dup := addrs[a]; dup {
				problems = append(problems, fmt.Sprintf("%s and %s must differ", other, name))
			}
			addrs[a] = name
		}
	}
	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// ReadKey reads a provider key file; "" is no key.
func ReadKey(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the provider key file %q: %w", path, err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", fmt.Errorf("the provider key file %q is empty", path)
	}
	return key, nil
}
