// Package config reads and validates the matchmaker's configuration from the environment.
//
// Load runs once per command and reports every problem at once rather than stopping at
// the first, so one start-up tells an operator everything wrong with a container's
// environment. Durations are Go duration strings ("30s", "5m") and the log level is a
// slog name (debug, info, warn, error).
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
	ModeServe   Mode = "serve"   // long-running HTTP service
	ModeMigrate Mode = "migrate" // one-shot schema migration
)

// Config is the fully resolved configuration for one command.
type Config struct {
	ListenAddr   string // MATCHMAKER_LISTEN_ADDR: public listener: the client match API
	InternalAddr string // MATCHMAKER_INTERNAL_ADDR: internal routes, behind service keys
	MetricsAddr  string // MATCHMAKER_METRICS_ADDR: health, readiness, metrics and pprof

	DatabaseURL string // MATCHMAKER_DATABASE_URL
	DBMaxConns  int32  // MATCHMAKER_DB_MAX_CONNS

	// ValkeyURL holds the queue's ordering index (D-M8). It is rebuilt from Postgres at
	// start, so it may be flushed or lost at any time without losing a queued party.
	ValkeyURL string // MATCHMAKER_VALKEY_URL

	// CallbackKeyPath is MATCHMAKER_CALLBACK_KEY_PATH: matchmaker_allocator.key, the key the
	// Allocator presents to register a match (03-matchmaker §8.2, §8.3).
	CallbackKeyPath string

	// GameServerKeyPath is MATCHMAKER_GAMESERVER_KEY_PATH: matchmaker_gameserver.key, the key a
	// game server presents when it reports its match ended. It is a separate role from the
	// Allocator's on purpose (§8.3, T1), so it is a separate file, and a role with no file is a
	// start that refuses rather than a route nobody can call.
	GameServerKeyPath string

	// ChatKeyPath is MATCHMAKER_CHAT_KEY_PATH: matchmaker_chat.key, the key the chat service
	// presents on the one route that answers who was in a formed match. Chat asks it for every
	// read and every send in a match channel, so a missing file is a chat channel that refuses
	// every caller with 401 — reported here, at boot, rather than at the first message.
	ChatKeyPath string

	// PatchReplayKeyPath is MATCHMAKER_PATCH_REPLAY_KEY_PATH: matchmaker_patch.key, the key Patch presents on
	// the same roster read, to check a host's replay upload against who was in the match. It is
	// optional, like Patch's other late keys: unset leaves the role out and the read answers 401
	// to Patch, which refuses player replay uploads rather than accepting them unchecked.
	PatchReplayKeyPath string

	// PrivacyKeyPath is MATCHMAKER_PRIVACY_KEY_PATH: matchmaker_session.key, the key Session's
	// privacy worker presents on the two subject routes (a player's export and erasure,
	// design/41). Optional: unset leaves the role out and both routes answer 401.
	PrivacyKeyPath string

	// Retention (design/41 §6): how long a finished match, a finished queue entry and a
	// registered match are kept, and how often the sweep runs. Zero keeps.
	RetentionMatches       time.Duration // MATCHMAKER_RETENTION_MATCHES
	RetentionQueueEntries  time.Duration // MATCHMAKER_RETENTION_QUEUE_ENTRIES
	RetentionMatchRecords  time.Duration // MATCHMAKER_RETENTION_MATCH_RECORDS
	RetentionSweepInterval time.Duration // MATCHMAKER_RETENTION_SWEEP_INTERVAL

	// EconomyURL is MATCHMAKER_ECONOMY_URL: the base URL of Economy's internal listener, which
	// takes the match claim. The claim path is appended by internal/economy.
	EconomyURL string

	// EconomyKeyPath is MATCHMAKER_ECONOMY_KEY_FILE: economy_matchmaker.key, the key this
	// service presents to Economy. Read at start-up, so a missing or truncated file is a
	// container that refuses to start rather than one that 401s every match end.
	EconomyKeyPath string

	// EconomyTimeout bounds one attempt at recording a claim.
	EconomyTimeout time.Duration // MATCHMAKER_ECONOMY_TIMEOUT

	// RosterItemPrefix is MATCHMAKER_ROSTER_ITEM_PREFIX: the item-id prefix a peer-hosted match's
	// signed roster lists per player as owned_items (for example "item."). Empty lists none.
	RosterItemPrefix string

	// AllocatorURL is MATCHMAKER_ALLOCATOR_URL: the base URL of the Allocator's internal listener,
	// where formation reserves a server for a match. The two paths are appended by
	// internal/allocation.
	AllocatorURL string

	// AllocatorKeyPath is MATCHMAKER_ALLOCATOR_KEY_FILE: allocator_matchmaker.key, the key this
	// service presents to the Allocator. Read at start-up, so a missing or truncated file is a
	// container that refuses to start rather than a lane that fails to form its first match.
	AllocatorKeyPath string

	// AllocatorTimeout bounds one attempt at reserving a server. A formation waiting on it holds a
	// claim on the lane's parties, so this is deliberately the same order as the claim's TTL.
	AllocatorTimeout time.Duration // MATCHMAKER_ALLOCATOR_TIMEOUT

	// SessionURL is MATCHMAKER_SESSION_URL: the base URL of Session's internal listener, where
	// formation reads each claimed party's roster. The roster path is appended by internal/session.
	SessionURL string

	// SessionKeyPath is MATCHMAKER_SESSION_KEY_FILE: session_matchmaker.key, the key this service
	// presents to Session. Read at start-up, so a missing or truncated file is a container that
	// refuses to start rather than a lane that fails to form its first match.
	SessionKeyPath string

	// SessionTimeout bounds one attempt at reading a party's roster, retry included. A formation
	// waiting on it holds a claim on the lane's parties, so it is the same order as the claim's TTL.
	SessionTimeout time.Duration // MATCHMAKER_SESSION_TIMEOUT

	// PlayerJWKSFile is MATCHMAKER_PLAYER_JWKS_FILE: the JWKS file Auth exports into a read-only
	// mount, and the trust root of every player token the public listener accepts (01-auth §5.2).
	// The player API and the formation roster read share it: both answer a player.
	PlayerJWKSFile string

	// PlayerJWKSURL is MATCHMAKER_PLAYER_JWKS_URL: Auth's JWKS over HTTP, for local development
	// only, where no exported file exists. It is ignored when PlayerJWKSFile is set, and compose
	// forbids it outright, because anything on otomo-net could answer as auth:8080.
	PlayerJWKSURL string

	PlayerIssuer   string // MATCHMAKER_PLAYER_ISSUER: https://auth.otomo.internal
	PlayerAudience string // MATCHMAKER_PLAYER_AUDIENCE: otomo:player

	// JWKSRefresh is how often a URL key set is re-fetched (MATCHMAKER_JWKS_REFRESH). The file
	// source re-stats its file every 30 s instead, so this is only read by a URL verifier.
	JWKSRefresh time.Duration

	// JWTClockSkew is the leeway on `exp` and `nbf` (MATCHMAKER_JWT_CLOCK_SKEW). Zero is allowed:
	// containers that share a clock source have no use for leeway.
	JWTClockSkew time.Duration

	// ClaimRetryInterval is how often the claim sweep looks for a match that ended and whose
	// claim Economy has not recorded yet.
	ClaimRetryInterval time.Duration // MATCHMAKER_CLAIM_RETRY_INTERVAL

	// PatchURL is MATCHMAKER_PATCH_URL: Patch's internal listener, where matchmaking.rules is
	// read from the live server manifest (03-matchmaker §8.1). Every pool's match_size,
	// party_max_size, lobby, transport and waits come from that document, not from here.
	PatchURL string
	// PatchKeyPath is MATCHMAKER_PATCH_KEY_FILE: patch_matchmaker.key, the key presented there.
	PatchKeyPath string
	// RulesChannel is the release channel the rules are read from (MATCHMAKER_RULES_CHANNEL).
	RulesChannel string
	// RulesPollInterval is how often the rules are polled (MATCHMAKER_RULES_POLL_INTERVAL).
	RulesPollInterval time.Duration
	// QueueMaxWait, when non-zero, replaces every pool's max_wait_seconds
	// (MATCHMAKER_QUEUE_MAX_WAIT), for load tests. Zero, the default, leaves the pools' own.
	QueueMaxWait time.Duration

	// FormationDebounce is how often the worker sweeps the lanes nobody poked. It is the
	// floor on formation latency, not its measure: a lane wake runs as soon as it is
	// coalesced.
	FormationDebounce time.Duration // MATCHMAKER_FORMATION_DEBOUNCE

	// FormationClaimTTL is how long a formation's claim on a party is held before an
	// interrupted attempt's parties return to the queue.
	FormationClaimTTL time.Duration // MATCHMAKER_FORMATION_CLAIM_TTL

	// RepairInterval is how often the repair pass asks the Allocator about formations that may
	// have left a server reserved and about active matches whose end never arrived (03-matchmaker
	// §9; design/19 MM-6 sets 30 s).
	RepairInterval time.Duration // MATCHMAKER_REPAIR_INTERVAL

	// RepairMinAge is how long a match must have been active before the repair pass asks about
	// it. A younger match's end, if it has one, is still on its way as a callback.
	RepairMinAge time.Duration // MATCHMAKER_REPAIR_MIN_AGE

	// Region is what a formed match records when the Allocator's descriptor names no region of
	// its own (§8.2). The transport is the pool's, from matchmaking.rules. It is also the
	// default region of region-aware matchmaking: the local Allocator's, where a party
	// without latency data plays (design/43).
	Region string // MATCHMAKER_REGION

	// FleetURL is MATCHMAKER_FLEET_URL: the fleet service's internal listener. Set, the
	// Matchmaker places matches in every enrolled region too, reaching each region's
	// Allocator through the fleet relay, and chooses a region per match from the players'
	// latencies (design/43). Empty: one region, the local Allocator's, exactly as before.
	FleetURL string
	// RegionWidenAfter is how long a party waits before it may also be matched in its
	// next-best region, and again for each region after that (MATCHMAKER_REGION_WIDEN_AFTER).
	// Zero never widens.
	RegionWidenAfter time.Duration
	// RegionMaxLatency is the worst-member latency a widened region may have
	// (MATCHMAKER_REGION_MAX_LATENCY, a duration such as 150ms).
	RegionMaxLatency time.Duration
	// RegionRefresh is how often the region catalogue (the fleet's regions and every
	// region's proxies) is re-read (MATCHMAKER_REGION_REFRESH).
	RegionRefresh time.Duration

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
		ListenAddr:         stringVar("MATCHMAKER_LISTEN_ADDR", ":8080"),
		InternalAddr:       stringVar("MATCHMAKER_INTERNAL_ADDR", ":8081"),
		MetricsAddr:        stringVar("MATCHMAKER_METRICS_ADDR", ":9090"),
		DatabaseURL:        stringVar("MATCHMAKER_DATABASE_URL", ""),
		DBMaxConns:         intVar("MATCHMAKER_DB_MAX_CONNS", 8, &problems),
		ValkeyURL:          stringVar("MATCHMAKER_VALKEY_URL", ""),
		CallbackKeyPath:    stringVar("MATCHMAKER_CALLBACK_KEY_PATH", ""),
		GameServerKeyPath:  stringVar("MATCHMAKER_GAMESERVER_KEY_PATH", ""),
		ChatKeyPath:        stringVar("MATCHMAKER_CHAT_KEY_PATH", ""),
		PatchReplayKeyPath: stringVar("MATCHMAKER_PATCH_REPLAY_KEY_PATH", ""),
		EconomyURL:         stringVar("MATCHMAKER_ECONOMY_URL", ""),
		EconomyKeyPath:     stringVar("MATCHMAKER_ECONOMY_KEY_FILE", ""),
		AllocatorURL:       stringVar("MATCHMAKER_ALLOCATOR_URL", ""),
		AllocatorKeyPath:   stringVar("MATCHMAKER_ALLOCATOR_KEY_FILE", ""),
		SessionURL:         stringVar("MATCHMAKER_SESSION_URL", ""),
		SessionKeyPath:     stringVar("MATCHMAKER_SESSION_KEY_FILE", ""),
		PlayerJWKSFile:     stringVar("MATCHMAKER_PLAYER_JWKS_FILE", ""),
		PlayerJWKSURL:      stringVar("MATCHMAKER_PLAYER_JWKS_URL", ""),
		PlayerIssuer:       stringVar("MATCHMAKER_PLAYER_ISSUER", ""),
		PlayerAudience:     stringVar("MATCHMAKER_PLAYER_AUDIENCE", ""),
		JWKSRefresh:        durVar("MATCHMAKER_JWKS_REFRESH", 30*time.Second, &problems),
		JWTClockSkew:       skewVar("MATCHMAKER_JWT_CLOCK_SKEW", 30*time.Second, &problems),

		EconomyTimeout:     durVar("MATCHMAKER_ECONOMY_TIMEOUT", 5*time.Second, &problems),
		RosterItemPrefix:   stringVar("MATCHMAKER_ROSTER_ITEM_PREFIX", ""),
		AllocatorTimeout:   durVar("MATCHMAKER_ALLOCATOR_TIMEOUT", 5*time.Second, &problems),
		SessionTimeout:     durVar("MATCHMAKER_SESSION_TIMEOUT", 5*time.Second, &problems),
		ClaimRetryInterval: durVar("MATCHMAKER_CLAIM_RETRY_INTERVAL", time.Second, &problems),

		PatchURL:          stringVar("MATCHMAKER_PATCH_URL", ""),
		PatchKeyPath:      stringVar("MATCHMAKER_PATCH_KEY_FILE", ""),
		RulesChannel:      stringVar("MATCHMAKER_RULES_CHANNEL", "live"),
		RulesPollInterval: durVar("MATCHMAKER_RULES_POLL_INTERVAL", 60*time.Second, &problems),
		QueueMaxWait:      skewVar("MATCHMAKER_QUEUE_MAX_WAIT", 0, &problems),

		FormationDebounce: durVar("MATCHMAKER_FORMATION_DEBOUNCE", time.Second, &problems),
		FormationClaimTTL: durVar("MATCHMAKER_FORMATION_CLAIM_TTL", 30*time.Second, &problems),
		RepairInterval:    durVar("MATCHMAKER_REPAIR_INTERVAL", 30*time.Second, &problems),
		RepairMinAge:      durVar("MATCHMAKER_REPAIR_MIN_AGE", time.Minute, &problems),

		PrivacyKeyPath:         stringVar("MATCHMAKER_PRIVACY_KEY_PATH", ""),
		RetentionMatches:       skewVar("MATCHMAKER_RETENTION_MATCHES", 90*24*time.Hour, &problems),
		RetentionQueueEntries:  skewVar("MATCHMAKER_RETENTION_QUEUE_ENTRIES", 30*24*time.Hour, &problems),
		RetentionMatchRecords:  skewVar("MATCHMAKER_RETENTION_MATCH_RECORDS", 90*24*time.Hour, &problems),
		RetentionSweepInterval: durVar("MATCHMAKER_RETENTION_SWEEP_INTERVAL", time.Hour, &problems),
		Region:                 stringVar("MATCHMAKER_REGION", "default"),
		FleetURL:               strings.TrimRight(stringVar("MATCHMAKER_FLEET_URL", ""), "/"),
		RegionWidenAfter:       skewVar("MATCHMAKER_REGION_WIDEN_AFTER", 20*time.Second, &problems),
		RegionMaxLatency:       durVar("MATCHMAKER_REGION_MAX_LATENCY", 150*time.Millisecond, &problems),
		RegionRefresh:          durVar("MATCHMAKER_REGION_REFRESH", 10*time.Second, &problems),
		ReadTimeout:            durVar("MATCHMAKER_READ_TIMEOUT", 10*time.Second, &problems),
		WriteTimeout:           durVar("MATCHMAKER_WRITE_TIMEOUT", 30*time.Second, &problems),
		IdleTimeout:            durVar("MATCHMAKER_IDLE_TIMEOUT", 120*time.Second, &problems),
		ShutdownTimeout:        durVar("MATCHMAKER_SHUTDOWN_TIMEOUT", 15*time.Second, &problems),
		LogLevel:               levelVar("MATCHMAKER_LOG_LEVEL", slog.LevelInfo, &problems),
	}

	if cfg.DatabaseURL == "" {
		problems = append(problems, "MATCHMAKER_DATABASE_URL is required")
	}

	if mode == ModeServe {
		// One key per role, and every role is required: a role the service loads no key for is
		// a route that refuses every caller, which is a deployment fault the start-up should
		// report rather than a 403 discovered at the first match end.
		if cfg.CallbackKeyPath == "" {
			problems = append(problems, "MATCHMAKER_CALLBACK_KEY_PATH is required")
		}
		if cfg.GameServerKeyPath == "" {
			problems = append(problems, "MATCHMAKER_GAMESERVER_KEY_PATH is required")
		}
		// Chat's key is required for the same reason: the route that answers a match's roster
		// admits no other caller, so a deployment without this file opens no match channel.
		if cfg.ChatKeyPath == "" {
			problems = append(problems, "MATCHMAKER_CHAT_KEY_PATH is required")
		}
		if cfg.EconomyURL == "" {
			problems = append(problems, "MATCHMAKER_ECONOMY_URL is required")
		}
		if cfg.EconomyKeyPath == "" {
			problems = append(problems, "MATCHMAKER_ECONOMY_KEY_FILE is required")
		}
		if cfg.AllocatorURL == "" {
			problems = append(problems, "MATCHMAKER_ALLOCATOR_URL is required")
		} else if err := validBaseURL(cfg.AllocatorURL); err != nil {
			problems = append(problems, fmt.Sprintf("MATCHMAKER_ALLOCATOR_URL %q %v", cfg.AllocatorURL, err))
		}
		if cfg.AllocatorKeyPath == "" {
			problems = append(problems, "MATCHMAKER_ALLOCATOR_KEY_FILE is required")
		}
		// Session is where formation reads a match's players from. A session url or key that is
		// missing is not a degraded roster: it is every match failing to be written, so it is
		// refused here with every other problem rather than at the first lane.
		if cfg.SessionURL == "" {
			problems = append(problems, "MATCHMAKER_SESSION_URL is required")
		} else if err := validBaseURL(cfg.SessionURL); err != nil {
			problems = append(problems, fmt.Sprintf("MATCHMAKER_SESSION_URL %q %v", cfg.SessionURL, err))
		}
		if cfg.SessionKeyPath == "" {
			problems = append(problems, "MATCHMAKER_SESSION_KEY_FILE is required")
		}
		// The player API verifies a token on every call, so a missing issuer, audience or key
		// source is every player request refused: a deployment fault reported at boot rather than
		// discovered by the first client that tries to queue.
		if cfg.PlayerIssuer == "" {
			problems = append(problems, "MATCHMAKER_PLAYER_ISSUER is required")
		}
		if cfg.PlayerAudience == "" {
			problems = append(problems, "MATCHMAKER_PLAYER_AUDIENCE is required")
		}
		if cfg.PlayerJWKSFile == "" && cfg.PlayerJWKSURL == "" {
			problems = append(problems,
				"MATCHMAKER_PLAYER_JWKS_FILE is required (MATCHMAKER_PLAYER_JWKS_URL instead, for local development only)")
		}
		if cfg.PlayerJWKSURL != "" {
			if parsed, err := url.Parse(cfg.PlayerJWKSURL); err != nil || parsed.Scheme == "" || parsed.Host == "" {
				problems = append(problems, fmt.Sprintf("MATCHMAKER_PLAYER_JWKS_URL %q is not an absolute URL", cfg.PlayerJWKSURL))
			}
		}
		if cfg.CallbackKeyPath != "" && cfg.CallbackKeyPath == cfg.GameServerKeyPath {
			problems = append(problems, "MATCHMAKER_CALLBACK_KEY_PATH and MATCHMAKER_GAMESERVER_KEY_PATH name the same file: the Allocator and a game server are different callers")
		}

		addrs := map[string]string{
			"MATCHMAKER_LISTEN_ADDR": cfg.ListenAddr, "MATCHMAKER_INTERNAL_ADDR": cfg.InternalAddr, "MATCHMAKER_METRICS_ADDR": cfg.MetricsAddr,
		}
		if cfg.InternalAddr == cfg.ListenAddr || cfg.InternalAddr == cfg.MetricsAddr || cfg.ListenAddr == cfg.MetricsAddr {
			problems = append(problems, fmt.Sprintf("the three listeners must be distinct: %v", addrs))
		}
		if cfg.ValkeyURL == "" {
			problems = append(problems, "MATCHMAKER_VALKEY_URL is required")
		}

		// The pools come from Patch. A URL or key that is missing is not a matchmaker with
		// default pools: there are none, so it would form nothing and refuse every enqueue.
		if cfg.PatchURL == "" {
			problems = append(problems, "MATCHMAKER_PATCH_URL is required")
		} else if err := validBaseURL(cfg.PatchURL); err != nil {
			problems = append(problems, fmt.Sprintf("MATCHMAKER_PATCH_URL %q %v", cfg.PatchURL, err))
		}
		if cfg.PatchKeyPath == "" {
			problems = append(problems, "MATCHMAKER_PATCH_KEY_FILE is required")
		}
		if !validRegion(cfg.RulesChannel) {
			problems = append(problems, fmt.Sprintf("MATCHMAKER_RULES_CHANNEL %q must be lowercase letters, digits and dashes", cfg.RulesChannel))
		}
		if cfg.FleetURL != "" {
			if u, err := url.Parse(cfg.FleetURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				problems = append(problems, fmt.Sprintf("MATCHMAKER_FLEET_URL %q is not an http(s) URL", cfg.FleetURL))
			}
		}
		if !validRegion(cfg.Region) {
			problems = append(problems, fmt.Sprintf("MATCHMAKER_REGION %q must be lowercase letters, digits and dashes", cfg.Region))
		}
	}

	if len(problems) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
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

// skewVar is durVar for MATCHMAKER_JWT_CLOCK_SKEW, with the one difference that zero is accepted.
// It has to be: a deployment whose containers share a clock source has no use for leeway, and
// refusing 0 would force it to state a small nonzero value that means something different from what
// it intends. Timeouts keep the positive-only rule, because there 0 means "no timeout" rather than
// "no leeway".
func skewVar(key string, def time.Duration, problems *[]string) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a duration", key, raw))
		return def
	}
	if d < 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q must not be negative", key, raw))
		return def
	}
	return d
}

// validBaseURL checks a service URL this process posts to. It is checked at load rather than left
// to the first request: a URL with no scheme makes http.Client fail on the first match, which is a
// lane that never forms rather than a container that does not start.
//
// A path is refused because the client appends its own routes: a base URL of
// http://allocator/edge would turn every reservation into /edge/internal/matches, which is a
// different route on a different service and not what naming that URL meant.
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

// validRegion accepts what the Allocator accepts for the region it stamps on a
// descriptor (design/22 §2.2): lowercase letters, digits and dashes, so a region name is
// one token in every place that carries it.
func validRegion(region string) bool {
	if region == "" {
		return false
	}
	for _, r := range region {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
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
