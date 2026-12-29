// Command chat is the Otomo chat service: channels with a lifetime, the messages in them with
// a per-channel sequence, the policy that decides what may be posted, and the fan-out that
// tells every adapter what was.
//
// It is stateful by design and stateless by convenience: messages live in Postgres, so two
// instances agree and a restart changes nothing a player can see; the rate limiter and the
// membership cache live in the process, because both are worth seconds and neither is worth a
// table. It holds no membership and no inventory: Session says who is in a party or a match and
// Economy says who owns an attachment, and this service asks.
//
// There are two commands. `serve` runs the listeners; `migrate` applies chat's own schema,
// which is the only schema it writes. The internal listener is for adapters, which reach this
// service with a service key; an optional player listener (CHAT_PLAYER_ADDR) is the built-in
// player adapter, which a game client reaches through the gateway with its own access token.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/chat/internal/chat"
	"github.com/otomo-live/otomo/services/chat/internal/config"
	"github.com/otomo-live/otomo/services/chat/internal/economy"
	"github.com/otomo-live/otomo/services/chat/internal/fanout"
	"github.com/otomo-live/otomo/services/chat/internal/playerapi"
	"github.com/otomo-live/otomo/services/chat/internal/playerauth"
	"github.com/otomo-live/otomo/services/chat/internal/rules"
	"github.com/otomo-live/otomo/services/chat/internal/server"
	"github.com/otomo-live/otomo/services/chat/internal/servicekey"
	"github.com/otomo-live/otomo/services/chat/internal/session"
	"github.com/otomo-live/otomo/services/chat/internal/store"
	"github.com/otomo-live/otomo/services/chat/internal/translate"
	"github.com/otomo-live/otomo/services/chat/migrations"
)

// version is the build identifier reported in the start-up log line and as chat_build_info on
// /metrics. The Docker build stamps it with -X main.version=${GIT_SHA}.
var version = "dev"

const (
	dbPingTimeout = 5 * time.Second

	usage = `usage: chat [command]

commands:
  serve    run the API and metrics listeners (default)
  migrate  apply chat's schema to CHAT_DATABASE_URL
`
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run dispatches the first argument and returns the process exit code. No arguments means
// serve. Anything unrecognised prints the usage and returns 2.
func run(args []string) int {
	if len(args) == 0 {
		return runServe(nil)
	}
	switch args[0] {
	case "serve":
		return runServe(args[1:])
	case "migrate":
		return runMigrate(args[1:])
	default:
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
}

// runServe runs the service until it is signalled.
//
// Start-up is fail-fast about what it can check locally (the database, the keys, the listeners)
// and patient about what it cannot: chat.rules comes from a Config release that may not exist
// yet, and a Valkey that is briefly down loses no message. So chat starts, refuses sends with
// not_configured until the first good document, reports itself unready in the meantime, and
// never refuses to serve a read because a policy document is missing.
func runServe(args []string) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	if code := parse(flags, args); code >= 0 {
		return code
	}

	cfg, err := config.Load(config.ModeServe)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := newLogger(cfg.LogLevel)
	log.Info("chat starting",
		slog.String("version", version),
		slog.String("internal_addr", cfg.InternalAddr),
		slog.String("player_addr", cfg.Player.Addr),
		slog.String("metrics_addr", cfg.MetricsAddr),
		slog.String("session_url", cfg.SessionURL),
		slog.String("matchmaker_url", cfg.MatchmakerURL),
		slog.String("economy_url", cfg.EconomyURL),
		slog.String("patch_url", cfg.PatchURL),
		slog.String("rules_channel", cfg.RulesChannel),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bootCtx, cancelBoot := context.WithTimeout(ctx, dbPingTimeout)
	defer cancelBoot()

	db, err := store.NewPool(bootCtx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		log.Error("postgres unusable at startup", slog.Any("error", err))
		return 1
	}
	defer db.Close()

	// The route table is checked before anything listens: a route with no class, or a class
	// that is not internal, is a failed start rather than a route a maintenance window leaves
	// open (R26).
	if err := server.CheckClasses(); err != nil {
		log.Error("route classes are wrong; refusing to start", slog.Any("error", err))
		return 1
	}

	keyPaths := map[servicekey.Role]string{servicekey.RoleAdapter: cfg.AdapterKeyPath}
	// chat_session.key is optional: without it the subject routes refuse every caller. A path
	// whose file does not exist yet (an older host that has not re-run generate-secrets.sh) is a
	// warning, not a failed start; a file that exists and is wrong still fails.
	if cfg.PrivacyKeyPath != "" {
		if _, err := os.Stat(cfg.PrivacyKeyPath); errors.Is(err, os.ErrNotExist) {
			log.Warn("CHAT_PRIVACY_KEY_PATH names no file; the subject routes stay off until it exists",
				slog.String("path", cfg.PrivacyKeyPath))
		} else {
			keyPaths[servicekey.RoleSession] = cfg.PrivacyKeyPath
		}
	}
	keys, err := servicekey.LoadKeys(keyPaths)
	if err != nil {
		log.Error("service keys unusable at startup", slog.Any("error", err))
		return 1
	}

	sessionKey, err := servicekey.LoadClientKey(cfg.SessionKeyPath)
	if err != nil {
		log.Error("the session key is unusable", slog.Any("error", err))
		return 1
	}
	matchmakerKey, err := servicekey.LoadClientKey(cfg.MatchmakerKeyPath)
	if err != nil {
		log.Error("the matchmaker key is unusable", slog.Any("error", err))
		return 1
	}
	economyKey, err := servicekey.LoadClientKey(cfg.EconomyKeyPath)
	if err != nil {
		log.Error("the economy key is unusable", slog.Any("error", err))
		return 1
	}
	patchKey, err := servicekey.LoadClientKey(cfg.PatchKeyPath)
	if err != nil {
		log.Error("the patch key is unusable", slog.Any("error", err))
		return 1
	}

	publisher, err := fanout.New(cfg.ValkeyURL)
	if err != nil {
		log.Error("valkey unusable at startup", slog.Any("error", err))
		return 1
	}
	defer publisher.Close()

	loader := rules.NewLoader(cfg.PatchURL, cfg.RulesChannel, patchKey, cfg.RulesPollInterval, log)

	// Membership is two reads from two services: a party's roster is Session's and a match's is
	// the Matchmaker's, so the domain holds one interface and each answer comes from the service
	// that owns the fact.
	membership := session.Membership{
		Party: session.New(cfg.SessionURL, sessionKey, cfg.SessionTimeout),
		Match: session.NewMatchmaker(cfg.MatchmakerURL, matchmakerKey, cfg.MatchmakerTimeout),
	}

	svc := chat.New(
		store.New(db),
		membership,
		economy.New(cfg.EconomyURL, economyKey, cfg.EconomyTimeout),
		publisher,
		loader.Current,
		cfg.MembershipCacheTTL,
	)
	svc.Log = log
	svc.Now = time.Now
	svc.Consent = store.New(db)

	// The age gate (design/41). Off by default, and then Session is never asked.
	policy, err := chat.ParseMinorPolicy(cfg.MinorPolicy)
	if err != nil {
		log.Error("CHAT_MINOR_POLICY is unusable", slog.Any("error", err))
		return 1
	}
	if policy != chat.MinorPolicyOff {
		svc.EnableAgeGate(session.Age{Client: membership.Party, UnknownRestricted: cfg.AgeUnknownRestricted}, policy, cfg.AgeCacheTTL)
		log.Info("chat minor policy on", slog.String("policy", string(policy)), slog.Bool("unknown_restricted", cfg.AgeUnknownRestricted))
	}

	// Translation is optional twice over: the deployment names an engine, and the published
	// chat.rules names the languages. Either one missing means messages are stored as written.
	var worker *translate.Worker
	if cfg.Translation.Provider != "none" {
		var engine translate.Engine
		key := ""
		if cfg.Translation.Provider == "egress" {
			egressKey, err := servicekey.LoadClientKey(cfg.Translation.EgressKeyPath)
			if err != nil {
				log.Error("the AI egress service key is unusable", slog.Any("error", err))
				return 1
			}
			engine = &translate.Egress{HTTP: &http.Client{Timeout: cfg.Translation.Timeout}, URL: cfg.Translation.EgressURL, Key: egressKey}
		} else {
			// The direct engines hold a provider key in this container, which design/45 moves to
			// the AI egress service: they keep working for the deprecation window.
			log.Warn("CHAT_TRANSLATION_PROVIDER " + cfg.Translation.Provider + " is deprecated: set it to egress and move the provider key to the AI egress service (design/45)")
		}
		if engine == nil && cfg.Translation.KeyPath != "" {
			raw, err := os.ReadFile(cfg.Translation.KeyPath)
			if err != nil {
				log.Error("the translation key is unreadable", slog.Any("error", err))
				return 1
			}
			key = strings.TrimSpace(string(raw))
		}
		if engine == nil {
			direct, err := translate.NewEngine(cfg.Translation.Provider, cfg.Translation.URL, key,
				cfg.Translation.Model, cfg.Translation.APIRevision, cfg.Translation.Thinking, cfg.Translation.Timeout)
			if err != nil {
				log.Error("the translation engine is unusable", slog.Any("error", err))
				return 1
			}
			engine = direct
		}
		worker = &translate.Worker{
			Engine:          engine,
			Store:           store.New(db),
			Rules:           loader.Current,
			OnSettled:       svc.Republish,
			Concurrency:     int(cfg.Translation.Concurrency),
			Timeout:         cfg.Translation.Timeout,
			RetryDelay:      cfg.Translation.RetryDelay,
			MaxOutputTokens: int(cfg.Translation.MaxOutputTokens),
			StaleAfter:      cfg.Translation.StaleAfter,
			Lease:           cfg.Translation.Lease,
			PollInterval:    cfg.Translation.PollInterval,
			Log:             log,
		}
		svc.Translator = worker
		log.Info("chat translation engine configured", slog.String("provider", engine.Name()),
			slog.String("model", cfg.Translation.Model))
	}

	cancelBoot()

	// The player listener is optional. It needs a way to hear the fan-out (one pattern
	// subscription, feeding the long polls), who is typing (Valkey, ephemeral) and Auth's keys.
	var player *playerapi.API
	if cfg.Player.Addr != "" {
		hub := fanout.NewHub()
		go publisher.Subscribe(ctx, hub, func(err error) {
			log.Warn("chat fan-out subscription dropped; long polls fall back to re-reading", slog.Any("error", err))
		})
		var verifier *playerauth.Verifier
		if cfg.Player.JWKSFile != "" {
			verifier = playerauth.NewFileVerifier(cfg.Player.JWKSFile, cfg.Player.Issuer, cfg.Player.Audience, cfg.Player.JWTClockSkew, log)
		} else {
			log.Warn("player jwks: fetching over HTTP; this is for local development only, set CHAT_PLAYER_JWKS_FILE in a deployment",
				slog.String("url", cfg.Player.JWKSURL))
			verifier = playerauth.NewURLVerifier(cfg.Player.JWKSURL, cfg.Player.Issuer, cfg.Player.Audience,
				cfg.Player.JWKSRefresh, cfg.Player.JWTClockSkew, log)
		}
		verifier.Start(ctx)
		player = &playerapi.API{
			Chat:       svc,
			Verifier:   verifier,
			Waker:      hub,
			Typing:     publisher,
			Settings:   store.New(db),
			Hold:       cfg.Player.Hold,
			TypingTTL:  cfg.Player.TypingTTL,
			MaxWaiters: int(cfg.Player.MaxWaiters),
			Kinds:      cfg.Player.Kinds,
			Log:        log,
		}
		log.Info("chat player listener configured", slog.String("player_addr", cfg.Player.Addr))
	}

	extra := append(loader.Collectors(), svc.Collectors()...)
	if worker != nil {
		extra = append(extra, worker.Collectors()...)
	}
	srv := server.New(cfg, server.Deps{
		Chat:     svc,
		Player:   player,
		Keys:     keys,
		Subjects: store.New(db),
		Ready:    readyCheck(db, loader),
		Extra:    extra,
		Version:  version,
		Logger:   log,
	})
	srv.SetReady(true)

	go loader.Run(ctx)
	if worker != nil {
		// The queue is the pending rows in Postgres, shared by every copy: the worker claims
		// them under a lease, so there is nothing to recover at start, and it claims nothing
		// until this copy's chat.rules has loaded (design/38-replica-audit.md, risk 1).
		go worker.Run(ctx)
	}
	go sweep(ctx, store.New(db), cfg.SweepInterval, cfg.RetentionMessages, log)

	if err := srv.Run(ctx); err != nil {
		log.Error("listener stopped with an error", slog.Any("error", err))
		return 1
	}
	log.Info("shutdown complete")
	return 0
}

// readyCheck composes the two things /readyz must be honest about: Postgres reachable, and a
// chat.rules document in force. A chat with no rules cannot accept a message at all, so
// reporting ready would send players to a service that can only refuse them.
//
// Both are cheap by construction — a cached ping and a pointer load — because a load balancer
// may call this every second.
func readyCheck(db *store.DB, loader *rules.Loader) func(context.Context) error {
	return func(ctx context.Context) error {
		var errs []error
		if err := db.Ready(ctx); err != nil {
			errs = append(errs, err)
		}
		if loader.Current() == nil {
			errs = append(errs, errors.New("chat.rules has not loaded yet"))
		}
		return errors.Join(errs...)
	}
}

// sweep deletes expired channels — and, through the foreign key, their messages — on an
// interval. It is the only thing that reclaims a party's or a match's history, so it runs even
// when nothing is being written: a quiet instance still has channels to forget.
//
// The same tick applies CHAT_RETENTION_MESSAGES: a message older than retention is deleted in
// bounded batches under an advisory lock, so of several copies one sweeps and the others skip.
func sweep(ctx context.Context, st *store.Store, every, retention time.Duration, log *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ids, err := st.SweepExpired(ctx, time.Now())
			if err != nil {
				if ctx.Err() == nil {
					log.Warn("expiry sweep failed", slog.Any("error", err))
				}
				continue
			}
			if len(ids) > 0 {
				log.Info("swept expired channels", slog.Int("channels", len(ids)))
			}
			if retention > 0 {
				n, _, err := st.SweepOldMessages(ctx, time.Now().Add(-retention), 1000)
				if err != nil {
					if ctx.Err() == nil {
						log.Warn("retention sweep failed", slog.Any("error", err))
					}
				} else if n > 0 {
					log.Info("retention sweep deleted old messages", slog.Int64("messages", n))
				}
			}
		}
	}
}

// runMigrate applies chat's schema and returns. It reads CHAT_DATABASE_URL and the log level and
// nothing else, so it runs on a fresh host before any service key exists.
func runMigrate(args []string) int {
	flags := flag.NewFlagSet("migrate", flag.ContinueOnError)
	if code := parse(flags, args); code >= 0 {
		return code
	}
	cfg, err := config.Load(config.ModeMigrate)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := newLogger(cfg.LogLevel)

	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		log.Error("cannot open postgres", slog.Any("error", err))
		return 1
	}
	defer db.Close()

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		log.Error("cannot set the goose dialect", slog.Any("error", err))
		return 1
	}
	if err := goose.Up(db, "."); err != nil {
		log.Error("migration failed", slog.Any("error", err))
		return 1
	}
	log.Info("migrations applied")
	return 0
}

// parse parses a command's flags. It returns -1 when the caller should carry on, or an exit code
// to return: 0 for an explicit -h, 2 for a malformed flag or a stray argument.
func parse(flags *flag.FlagSet, args []string) int {
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n\n%s", flags.Arg(0), usage)
		return 2
	}
	return -1
}

// newLogger returns the process-wide JSON logger: one JSON object per line on stdout.
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}
