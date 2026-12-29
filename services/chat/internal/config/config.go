// Package config reads and validates the chat service's configuration from the
// environment.
//
// Load runs once per command and reports every problem at once rather than stopping at the
// first, so one start-up tells an operator everything wrong with a container's environment.
// Durations are Go duration strings ("30s", "5m") and the log level is a slog name.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Mode names the command a configuration is loaded for: only serve needs the service
// keys, Valkey and the listeners.
type Mode string

const (
	ModeServe   Mode = "serve"
	ModeMigrate Mode = "migrate"
)

// Config is the fully resolved configuration for one command.
type Config struct {
	// InternalAddr is CHAT_INTERNAL_ADDR: the adapters' API. An adapter presents a D4 service
	// key and names the player the call is for. Nothing on the gateway routes here; players
	// reach chat on the optional player listener (Player.Addr) instead.
	InternalAddr string
	// MetricsAddr is CHAT_METRICS_ADDR: health, readiness, metrics and pprof.
	MetricsAddr string

	DatabaseURL string // CHAT_DATABASE_URL
	DBMaxConns  int32  // CHAT_DB_MAX_CONNS

	// ValkeyURL is CHAT_VALKEY_URL: the fan-out transport, and the ephemeral typing sets of the
	// player API. Nothing else is kept there, so it may be lost or flushed without losing a
	// message.
	ValkeyURL string

	// AdapterKeyPath is CHAT_ADAPTER_KEY_PATH: chat_adapter.key, the key every adapter
	// presents. An adapter is the only caller chat has.
	AdapterKeyPath string

	// SessionURL and SessionKeyPath are where party membership is asked: Session's internal
	// listener, and session_chat.key, the key presented there.
	SessionURL     string
	SessionKeyPath string
	SessionTimeout time.Duration // CHAT_SESSION_TIMEOUT

	// MatchmakerURL, MatchmakerKeyPath and MatchmakerTimeout are where match membership is
	// asked. A match's roster is the Matchmaker's — its match_player rows are written at
	// formation and outlive the party that formed the match — so it is a second listener with
	// its own key (matchmaker_chat.key), not a second path on Session.
	MatchmakerURL     string
	MatchmakerKeyPath string
	MatchmakerTimeout time.Duration // CHAT_MATCHMAKER_TIMEOUT

	// EconomyURL and EconomyKeyPath are where attachment ownership is asked: Economy's
	// internal listener, and economy_chat.key, the key presented there.
	EconomyURL     string
	EconomyKeyPath string
	EconomyTimeout time.Duration // CHAT_ECONOMY_TIMEOUT

	// PatchURL and PatchKeyPath are where chat.rules is read from: Patch's internal
	// listener and patch_chat.key, the key presented there.
	PatchURL          string
	PatchKeyPath      string
	RulesChannel      string        // CHAT_RULES_CHANNEL
	RulesPollInterval time.Duration // CHAT_RULES_POLL_INTERVAL

	// MembershipCacheTTL is how long Session's answer about one player in one party or
	// match is reused (CHAT_MEMBERSHIP_CACHE_TTL). Short on purpose: it is what keeps a
	// channel from consulting Session on every keystroke without making a party's change
	// of membership invisible.
	MembershipCacheTTL time.Duration

	// SweepInterval is how often expired channels are deleted, messages and all
	// (CHAT_SWEEP_INTERVAL). The retention sweep runs on the same interval.
	SweepInterval time.Duration

	// RetentionMessages is CHAT_RETENTION_MESSAGES: a message older than this is deleted by the
	// sweep, whatever channel it is in. 0 keeps messages until their channel expires or the
	// per-channel count in chat.rules trims them. Default 8760h (365 days).
	RetentionMessages time.Duration

	// PrivacyKeyPath is CHAT_PRIVACY_KEY_PATH: chat_session.key, the key Session's privacy
	// orchestrator presents on the subject routes (export and erase one player). Empty leaves
	// those routes refusing every caller.
	PrivacyKeyPath string

	// MinorPolicy is CHAT_MINOR_POLICY: off (the default; Session is never asked), read_only
	// or refuse — what a minor without consent may do (design/41).
	MinorPolicy string
	// AgeUnknownRestricted is CHAT_AGE_UNKNOWN_RESTRICTED: a player whose age the game has not
	// recorded is treated as a restricted minor too. Default false.
	AgeUnknownRestricted bool
	// AgeCacheTTL is CHAT_AGE_CACHE_TTL: how long Session's age answer is reused. Default 30s.
	AgeCacheTTL time.Duration

	// Player is the optional player-facing listener: the built-in player adapter. It is off
	// unless CHAT_PLAYER_ADDR is set.
	Player Player

	// Translation is the machine translation engine (CHAT_TRANSLATION_*). Provider "" or
	// "none" runs none, and chat.rules' translation block is then ignored. What to translate
	// into is the document's; which engine, and its credentials, is the deployment's.
	Translation Translation

	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        slog.Level
}

// Player configures the player-facing listener (CHAT_PLAYER_*). Its token verification follows
// Session's and Economy's player domain: Auth's JWKS (the exported file in a deployment, the URL
// for local development), issuer and audience.
type Player struct {
	Addr         string        // CHAT_PLAYER_ADDR: "" runs no player listener
	JWKSFile     string        // CHAT_PLAYER_JWKS_FILE: the JWKS Auth exports
	JWKSURL      string        // CHAT_PLAYER_JWKS_URL, for local development only
	Issuer       string        // CHAT_PLAYER_ISSUER
	Audience     string        // CHAT_PLAYER_AUDIENCE
	JWKSRefresh  time.Duration // CHAT_JWKS_REFRESH
	JWTClockSkew time.Duration // CHAT_JWT_CLOCK_SKEW
	// Hold is how long a message whose translation is pending is held back from another
	// player's read, counted from its sent_at (CHAT_PLAYER_HOLD).
	Hold time.Duration
	// TypingTTL is how long one typing=true lasts unless refreshed (CHAT_PLAYER_TYPING_TTL).
	TypingTTL time.Duration
	// Kinds are the channel kinds the player listener serves (CHAT_PLAYER_KINDS): party and match
	// by default. The global channel is open to every signed-in player, its typing list names
	// every typer, and translating it is a paid call per message, so it is opt-in.
	Kinds []string
	// MaxWaiters bounds the long polls one player may hold open at once (CHAT_PLAYER_MAX_WAITERS).
	MaxWaiters int32
}

// Translation configures the engine and its worker.
type Translation struct {
	// Provider is CHAT_TRANSLATION_PROVIDER: none, egress (the AI egress service, which holds the
	// key, the daily cap and the kill switch; design/45), or the deprecated direct engines gemini,
	// anthropic and http, which hold a provider key in this container.
	Provider        string
	EgressURL       string        // CHAT_AI_EGRESS_URL: the egress service's internal listener
	EgressKeyPath   string        // CHAT_AI_EGRESS_KEY_FILE: the ai_chat service key
	URL             string        // CHAT_TRANSLATION_URL: the gemini or anthropic base URL override, or the http engine's endpoint
	KeyPath         string        // CHAT_TRANSLATION_KEY_FILE: the gemini or anthropic API key, or the http engine's bearer token
	Model           string        // CHAT_TRANSLATION_MODEL (gemini, anthropic)
	APIRevision     string        // CHAT_TRANSLATION_API_REVISION (gemini's Api-Revision header)
	Thinking        string        // CHAT_TRANSLATION_THINKING (gemini's thinking_level)
	Timeout         time.Duration // CHAT_TRANSLATION_TIMEOUT: one engine attempt
	Concurrency     int32         // CHAT_TRANSLATION_CONCURRENCY: engine calls in flight on this copy
	RetryDelay      time.Duration // CHAT_TRANSLATION_RETRY_DELAY: before the single retry
	MaxOutputTokens int32         // CHAT_TRANSLATION_MAX_OUTPUT_TOKENS
	StaleAfter      time.Duration // CHAT_TRANSLATION_STALE_AFTER: older pending messages are settled as failed
	// Lease is how long a copy's claim on a pending message lasts (CHAT_TRANSLATION_LEASE). A
	// message whose claimer died is translated by another copy once it runs out, so it bounds
	// the delay a killed copy costs; it must outlast one job (two attempts and the retry delay).
	Lease time.Duration
	// PollInterval is how often the worker looks for pending messages nobody holds
	// (CHAT_TRANSLATION_POLL_INTERVAL). A send on this copy wakes it at once; the poll is for
	// another copy's leftovers.
	PollInterval time.Duration
}

// Load builds the Config for mode. A malformed value is not fatal on its own: its default
// is used and the problem recorded, so the returned error names every variable that needs
// fixing at once.
func Load(mode Mode) (Config, error) {
	var problems []string

	cfg := Config{
		InternalAddr:         stringVar("CHAT_INTERNAL_ADDR", ":8081"),
		MetricsAddr:          stringVar("CHAT_METRICS_ADDR", ":9090"),
		DatabaseURL:          stringVar("CHAT_DATABASE_URL", ""),
		DBMaxConns:           intVar("CHAT_DB_MAX_CONNS", 8, &problems),
		ValkeyURL:            stringVar("CHAT_VALKEY_URL", ""),
		AdapterKeyPath:       stringVar("CHAT_ADAPTER_KEY_PATH", ""),
		SessionURL:           stringVar("CHAT_SESSION_URL", ""),
		SessionKeyPath:       stringVar("CHAT_SESSION_KEY_FILE", ""),
		SessionTimeout:       durVar("CHAT_SESSION_TIMEOUT", 2*time.Second, &problems),
		MatchmakerURL:        stringVar("CHAT_MATCHMAKER_URL", ""),
		MatchmakerKeyPath:    stringVar("CHAT_MATCHMAKER_KEY_FILE", ""),
		MatchmakerTimeout:    durVar("CHAT_MATCHMAKER_TIMEOUT", 2*time.Second, &problems),
		EconomyURL:           stringVar("CHAT_ECONOMY_URL", ""),
		EconomyKeyPath:       stringVar("CHAT_ECONOMY_KEY_FILE", ""),
		EconomyTimeout:       durVar("CHAT_ECONOMY_TIMEOUT", 2*time.Second, &problems),
		PatchURL:             stringVar("CHAT_PATCH_URL", ""),
		PatchKeyPath:         stringVar("CHAT_PATCH_KEY_FILE", ""),
		RulesChannel:         stringVar("CHAT_RULES_CHANNEL", "live"),
		RulesPollInterval:    durVar("CHAT_RULES_POLL_INTERVAL", 60*time.Second, &problems),
		MembershipCacheTTL:   durVar("CHAT_MEMBERSHIP_CACHE_TTL", 5*time.Second, &problems),
		SweepInterval:        durVar("CHAT_SWEEP_INTERVAL", time.Minute, &problems),
		RetentionMessages:    retentionVar("CHAT_RETENTION_MESSAGES", 365*24*time.Hour, &problems),
		PrivacyKeyPath:       stringVar("CHAT_PRIVACY_KEY_PATH", ""),
		MinorPolicy:          stringVar("CHAT_MINOR_POLICY", "off"),
		AgeUnknownRestricted: boolVar("CHAT_AGE_UNKNOWN_RESTRICTED", false, &problems),
		AgeCacheTTL:          durVar("CHAT_AGE_CACHE_TTL", 30*time.Second, &problems),
		ReadTimeout:          durVar("CHAT_READ_TIMEOUT", 10*time.Second, &problems),
		WriteTimeout:         durVar("CHAT_WRITE_TIMEOUT", 30*time.Second, &problems),
		IdleTimeout:          durVar("CHAT_IDLE_TIMEOUT", 120*time.Second, &problems),
		ShutdownTimeout:      durVar("CHAT_SHUTDOWN_TIMEOUT", 15*time.Second, &problems),
		LogLevel:             levelVar("CHAT_LOG_LEVEL", slog.LevelInfo, &problems),
		Player: Player{
			Addr:         stringVar("CHAT_PLAYER_ADDR", ""),
			JWKSFile:     stringVar("CHAT_PLAYER_JWKS_FILE", ""),
			JWKSURL:      stringVar("CHAT_PLAYER_JWKS_URL", ""),
			Issuer:       stringVar("CHAT_PLAYER_ISSUER", ""),
			Audience:     stringVar("CHAT_PLAYER_AUDIENCE", ""),
			JWKSRefresh:  durVar("CHAT_JWKS_REFRESH", 30*time.Second, &problems),
			JWTClockSkew: skewVar("CHAT_JWT_CLOCK_SKEW", 30*time.Second, &problems),
			Hold:         durVar("CHAT_PLAYER_HOLD", 2500*time.Millisecond, &problems),
			TypingTTL:    durVar("CHAT_PLAYER_TYPING_TTL", 5*time.Second, &problems),
			MaxWaiters:   intVar("CHAT_PLAYER_MAX_WAITERS", 4, &problems),
			Kinds:        kindsVar("CHAT_PLAYER_KINDS", []string{"party", "match"}, &problems),
		},
		Translation: Translation{
			Provider:        stringVar("CHAT_TRANSLATION_PROVIDER", "none"),
			URL:             stringVar("CHAT_TRANSLATION_URL", ""),
			EgressURL:       stringVar("CHAT_AI_EGRESS_URL", ""),
			EgressKeyPath:   stringVar("CHAT_AI_EGRESS_KEY_FILE", ""),
			KeyPath:         stringVar("CHAT_TRANSLATION_KEY_FILE", ""),
			Model:           stringVar("CHAT_TRANSLATION_MODEL", ""),
			APIRevision:     stringVar("CHAT_TRANSLATION_API_REVISION", ""),
			Thinking:        stringVar("CHAT_TRANSLATION_THINKING", ""),
			Timeout:         durVar("CHAT_TRANSLATION_TIMEOUT", 8*time.Second, &problems),
			Concurrency:     intVar("CHAT_TRANSLATION_CONCURRENCY", 4, &problems),
			RetryDelay:      durVar("CHAT_TRANSLATION_RETRY_DELAY", 500*time.Millisecond, &problems),
			MaxOutputTokens: intVar("CHAT_TRANSLATION_MAX_OUTPUT_TOKENS", 1024, &problems),
			StaleAfter:      durVar("CHAT_TRANSLATION_STALE_AFTER", 2*time.Minute, &problems),
			Lease:           durVar("CHAT_TRANSLATION_LEASE", 30*time.Second, &problems),
			PollInterval:    durVar("CHAT_TRANSLATION_POLL_INTERVAL", 2*time.Second, &problems),
		},
	}

	if cfg.DatabaseURL == "" {
		problems = append(problems, "CHAT_DATABASE_URL is required")
	}
	switch cfg.MinorPolicy {
	case "off", "read_only", "refuse":
	default:
		problems = append(problems, fmt.Sprintf("CHAT_MINOR_POLICY %q is not one of off, read_only, refuse", cfg.MinorPolicy))
	}

	if mode == ModeServe {
		// Every one of these is a route that refuses every caller without it. Reporting it
		// at start-up is a container that will not run; reporting it at the first send is a
		// 503 nobody sees until a player complains.
		if cfg.ValkeyURL == "" {
			problems = append(problems, "CHAT_VALKEY_URL is required: it is the fan-out transport")
		}
		if cfg.AdapterKeyPath == "" {
			problems = append(problems, "CHAT_ADAPTER_KEY_PATH is required")
		}
		if cfg.SessionURL == "" {
			problems = append(problems, "CHAT_SESSION_URL is required")
		} else if err := validBaseURL(cfg.SessionURL); err != nil {
			problems = append(problems, fmt.Sprintf("CHAT_SESSION_URL %q %v", cfg.SessionURL, err))
		}
		if cfg.SessionKeyPath == "" {
			problems = append(problems, "CHAT_SESSION_KEY_FILE is required")
		}
		// A match channel's audience is the Matchmaker's answer, so without this listener every
		// match channel refuses its own players with membership_unavailable.
		if cfg.MatchmakerURL == "" {
			problems = append(problems, "CHAT_MATCHMAKER_URL is required")
		} else if err := validBaseURL(cfg.MatchmakerURL); err != nil {
			problems = append(problems, fmt.Sprintf("CHAT_MATCHMAKER_URL %q %v", cfg.MatchmakerURL, err))
		}
		if cfg.MatchmakerKeyPath == "" {
			problems = append(problems, "CHAT_MATCHMAKER_KEY_FILE is required")
		}
		if cfg.EconomyURL == "" {
			problems = append(problems, "CHAT_ECONOMY_URL is required")
		} else if err := validBaseURL(cfg.EconomyURL); err != nil {
			problems = append(problems, fmt.Sprintf("CHAT_ECONOMY_URL %q %v", cfg.EconomyURL, err))
		}
		if cfg.EconomyKeyPath == "" {
			problems = append(problems, "CHAT_ECONOMY_KEY_FILE is required")
		}
		// chat.rules is where the attachment set, the length, the rate limits and the NG list
		// are. Without a route to it the service would have no policy at all, so the URL
		// and the key are required even though the document may not exist yet: it starts,
		// refuses sends until the first good document, and says so on /readyz.
		if cfg.PatchURL == "" {
			problems = append(problems, "CHAT_PATCH_URL is required")
		} else if err := validBaseURL(cfg.PatchURL); err != nil {
			problems = append(problems, fmt.Sprintf("CHAT_PATCH_URL %q %v", cfg.PatchURL, err))
		}
		if cfg.PatchKeyPath == "" {
			problems = append(problems, "CHAT_PATCH_KEY_FILE is required")
		}
		if !validChannel(cfg.RulesChannel) {
			problems = append(problems, fmt.Sprintf("CHAT_RULES_CHANNEL %q must be lowercase letters, digits and dashes", cfg.RulesChannel))
		}
		switch t := cfg.Translation; t.Provider {
		case "none":
		case "egress":
			if t.EgressURL == "" {
				problems = append(problems, "CHAT_AI_EGRESS_URL is required for the egress provider")
			} else if err := validBaseURL(t.EgressURL); err != nil {
				problems = append(problems, fmt.Sprintf("CHAT_AI_EGRESS_URL %q %v", t.EgressURL, err))
			}
			if t.EgressKeyPath == "" {
				problems = append(problems, "CHAT_AI_EGRESS_KEY_FILE is required for the egress provider")
			}
		case "gemini":
			if t.KeyPath == "" {
				problems = append(problems, "CHAT_TRANSLATION_KEY_FILE is required for the gemini provider")
			}
			if t.Model == "" {
				problems = append(problems, "CHAT_TRANSLATION_MODEL is required for the gemini provider")
			}
			if t.URL != "" {
				if err := validBaseURL(t.URL); err != nil {
					problems = append(problems, fmt.Sprintf("CHAT_TRANSLATION_URL %q %v", t.URL, err))
				}
			}
		case "anthropic":
			if t.KeyPath == "" {
				problems = append(problems, "CHAT_TRANSLATION_KEY_FILE is required for the anthropic provider")
			}
			if t.Model == "" {
				problems = append(problems, "CHAT_TRANSLATION_MODEL is required for the anthropic provider")
			}
			if t.URL != "" {
				if err := validBaseURL(t.URL); err != nil {
					problems = append(problems, fmt.Sprintf("CHAT_TRANSLATION_URL %q %v", t.URL, err))
				}
			}
		case "http":
			if u, err := url.Parse(t.URL); t.URL == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				problems = append(problems, fmt.Sprintf("CHAT_TRANSLATION_URL %q must be the http engine's http(s) endpoint", t.URL))
			}
		default:
			problems = append(problems, fmt.Sprintf("CHAT_TRANSLATION_PROVIDER %q is not none, egress, gemini, anthropic or http", t.Provider))
		}
		if t := cfg.Translation; t.Provider != "none" && t.Lease <= 2*t.Timeout+t.RetryDelay {
			problems = append(problems, fmt.Sprintf("CHAT_TRANSLATION_LEASE %s must be longer than one job: two CHAT_TRANSLATION_TIMEOUT attempts and CHAT_TRANSLATION_RETRY_DELAY (%s)", t.Lease, 2*t.Timeout+t.RetryDelay))
		}
		if p := cfg.Player; p.Addr != "" {
			switch {
			case p.JWKSFile == "" && p.JWKSURL == "":
				problems = append(problems, "CHAT_PLAYER_JWKS_FILE is required with CHAT_PLAYER_ADDR (CHAT_PLAYER_JWKS_URL instead, for local development only)")
			case p.JWKSFile != "" && p.JWKSURL != "":
				problems = append(problems, "set CHAT_PLAYER_JWKS_FILE or CHAT_PLAYER_JWKS_URL, not both")
			}
			if p.JWKSURL != "" {
				if parsed, err := url.Parse(p.JWKSURL); err != nil || parsed.Scheme == "" || parsed.Host == "" {
					problems = append(problems, fmt.Sprintf("CHAT_PLAYER_JWKS_URL %q is not an absolute URL", p.JWKSURL))
				}
			}
			if p.Issuer == "" {
				problems = append(problems, "CHAT_PLAYER_ISSUER is required with CHAT_PLAYER_ADDR")
			}
			if p.Audience == "" {
				problems = append(problems, "CHAT_PLAYER_AUDIENCE is required with CHAT_PLAYER_ADDR")
			}
			if p.Addr == cfg.InternalAddr || p.Addr == cfg.MetricsAddr {
				problems = append(problems, fmt.Sprintf("CHAT_PLAYER_ADDR %q must differ from CHAT_INTERNAL_ADDR and CHAT_METRICS_ADDR", p.Addr))
			}
		}
		if cfg.InternalAddr == cfg.MetricsAddr {
			problems = append(problems, fmt.Sprintf("CHAT_INTERNAL_ADDR and CHAT_METRICS_ADDR are both %q", cfg.InternalAddr))
		}
	}

	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// retentionVar parses key as a Go duration that may be 0 (keep), recording a problem and
// returning def when it is negative or malformed.
func retentionVar(key string, def time.Duration, problems *[]string) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a duration of 0 or more", key, raw))
		return def
	}
	return d
}

// boolVar parses key as a boolean, recording a problem and returning def when it is not one.
func boolVar(key string, def bool, problems *[]string) bool {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not true or false", key, raw))
		return def
	}
	return b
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

// kindsVar parses a comma list of channel kinds.
func kindsVar(key string, def []string, problems *[]string) []string {
	raw := os.Getenv(key)
	if strings.TrimSpace(raw) == "" {
		return def
	}
	var out []string
	for _, k := range strings.Split(raw, ",") {
		k = strings.TrimSpace(k)
		switch k {
		case "party", "match", "global":
			out = append(out, k)
		default:
			*problems = append(*problems, fmt.Sprintf("%s has %q, which is not party, match or global", key, k))
		}
	}
	if len(out) == 0 {
		return def
	}
	return out
}

// skewVar is durVar with zero allowed: a deployment that does not want clock leeway says so.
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

// levelVar parses key as a slog level name, recording a problem and returning def when it
// is not.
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

// validBaseURL checks a service URL this process calls. A URL with no scheme makes the
// http client fail on the first send, which is every message refused rather than a
// container that does not start. A path is refused because the clients append their own
// routes.
func validBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("is not a URL: %v", err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("must be an http or https URL")
	case u.Host == "":
		return errors.New("must name a host")
	case u.Path != "" && u.Path != "/":
		return errors.New("must be a base URL with no path: the client appends its own")
	case u.RawQuery != "" || u.Fragment != "":
		return errors.New("must not carry a query or a fragment")
	}
	return nil
}

// validChannel accepts a release channel name: lowercase letters, digits and dashes, so a
// channel is one token in a path and in a log line.
func validChannel(channel string) bool {
	if channel == "" {
		return false
	}
	for _, r := range channel {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}
