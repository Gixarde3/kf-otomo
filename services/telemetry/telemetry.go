// Command telemetry is the Otomo telemetry and crash-reporting service (design/36).
//
// It takes two things from a game client and keeps only what the question needs, for a bounded time:
// how the client is doing (session health, frame times, load times, latency, by version, OS and GPU)
// and what is crashing (grouped by a stable fingerprint, with a regression rule and a triage state).
// It is optional: a compose profile, switched on per deployment.
//
// One binary, two commands. serve runs the HTTP service and the retention sweep; migrate applies the
// embedded goose migrations as a separate one-shot step, as in every other service.
//
// # What it does not know
//
// design/29: a platform service may not know a game's word. This service knows no event name: the
// allow-list of gameplay events is the operator's document (TELEMETRY_EVENT_SCHEMA_FILE), closed by
// default. It knows no client IP: nothing reads one. It knows no player id: only an HMAC of it.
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
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/telemetry/internal/api"
	"github.com/otomo-live/otomo/services/telemetry/internal/auth"
	"github.com/otomo-live/otomo/services/telemetry/internal/config"
	"github.com/otomo-live/otomo/services/telemetry/internal/limiter"
	"github.com/otomo-live/otomo/services/telemetry/internal/logstore"
	"github.com/otomo-live/otomo/services/telemetry/internal/metrics"
	"github.com/otomo-live/otomo/services/telemetry/internal/schema"
	"github.com/otomo-live/otomo/services/telemetry/internal/server"
	"github.com/otomo-live/otomo/services/telemetry/internal/servicekey"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
	"github.com/otomo-live/otomo/services/telemetry/internal/sweep"
	vers "github.com/otomo-live/otomo/services/telemetry/internal/version"
	"github.com/otomo-live/otomo/services/telemetry/migrations"
)

// version is stamped by the Docker build with -X main.version=${GIT_SHA}.
var version = "dev"

const (
	bootTimeout = 5 * time.Second

	usage = `usage: telemetry [command]

commands:
  serve    run the HTTP service and the retention sweep (default)
  migrate  apply the embedded database migrations
`
)

func main() { os.Exit(run(os.Args[1:])) }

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

// runServe is fail-fast: configuration, the HMAC key, the event schema, the log volume, Postgres, the
// schema and Valkey are checked before readiness is set, so a misconfigured container dies with one
// specific message rather than answering 500 to every call.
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
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	log.Info("telemetry starting", slog.String("version", version), slog.String("listen_addr", cfg.ListenAddr), slog.String("metrics_addr", cfg.MetricsAddr))

	key, err := config.HMACKey(cfg.HMACKeyFile)
	if err != nil {
		log.Error("cannot load the HMAC key", slog.Any("error", err))
		return 1
	}
	sch, err := schema.Load(cfg.EventSchemaFile)
	if err != nil {
		log.Error("cannot load the event schema", slog.Any("error", err))
		return 1
	}
	if len(sch.Events) == 0 {
		log.Warn("no event schema is configured: every gameplay event will be dropped; sessions and crashes are unaffected")
	} else {
		log.Info("event schema loaded", slog.Int("events", len(sch.Events)))
	}
	logs, err := logstore.New(cfg.LogRoot, cfg.LogMaxBytes)
	if err != nil {
		log.Error("the log volume is unusable", slog.Any("error", err))
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	verifier := newVerifier(cfg.PlayerJWKSFile, cfg.PlayerJWKSURL, cfg.PlayerIssuer, cfg.PlayerAudience, cfg, false)
	verifier.Start(ctx)
	staffVerifier := newVerifier(cfg.StaffJWKSFile, cfg.StaffJWKSURL, cfg.StaffIssuer, cfg.StaffAudience, cfg, true)
	staffVerifier.Start(ctx)

	bootCtx, cancelBoot := context.WithTimeout(ctx, bootTimeout)
	db, err := store.NewPool(bootCtx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		cancelBoot()
		log.Error("postgres unusable at startup", slog.Any("error", err))
		return 1
	}
	defer db.Close()
	if err := db.Migrated(bootCtx); err != nil {
		cancelBoot()
		log.Error("the telemetry schema is not ready", slog.Any("error", err))
		return 1
	}
	if err := db.EnsurePartitions(bootCtx, time.Now()); err != nil {
		cancelBoot()
		log.Error("cannot create the session partitions", slog.Any("error", err))
		return 1
	}
	cancelBoot()

	lim, err := limiter.NewValkey(cfg.ValkeyURL, map[limiter.Scope]limiter.Limit{
		limiter.ScopeBatch:       {RatePerMin: cfg.BatchesPerMin, DailyQuota: cfg.BatchesPerDay},
		limiter.ScopeEvents:      {RatePerMin: 1 << 30, DailyQuota: cfg.EventsPerDay},
		limiter.ScopeCrash:       {RatePerMin: cfg.CrashesPerMin, DailyQuota: cfg.CrashesPerDay},
		limiter.ScopeCrashGlobal: {RatePerMin: cfg.GlobalCrashesPerMin, DailyQuota: cfg.GlobalCrashesPerDay},
	})
	if err != nil {
		log.Error("cannot build the rate limiter", slog.Any("error", err))
		return 1
	}
	defer lim.Close()

	versions, err := vers.NewPolicy(cfg.VersionShape, cfg.NewestVersion)
	if err != nil {
		log.Error("the version policy is invalid", slog.Any("error", err))
		return 1
	}
	if cfg.NewestVersion == "" {
		log.Warn("TELEMETRY_NEWEST_VERSION is not set: a client can claim any release-shaped version; set it to the newest release you have published")
	}
	m := metrics.New(cfg.LogMaxBytes)
	job := &sweep.Job{
		DB: db, Logs: logs, Rec: m, Log: log,
		Retention: sweep.Retention{
			Sessions: cfg.SessionRetention, Rollups: cfg.RollupRetention, Devices: cfg.DeviceRetention,
			CrashEvents: cfg.CrashEventRetention, CrashGroups: cfg.CrashGroupRetention,
		},
	}
	go job.Run(ctx, cfg.SweepInterval)

	// The internal listener (design/41): Session's privacy orchestrator exports or erases one player.
	// Off unless TELEMETRY_INTERNAL_ADDR and TELEMETRY_PRIVACY_KEY_PATH are both set. A key path whose
	// file does not exist yet (an older host that has not re-run generate-secrets.sh) leaves it off
	// with a warning; a file that exists and is wrong fails the start.
	var internalHandlers map[string]http.Handler
	var privacyKey servicekey.Key
	if cfg.InternalAddr != "" {
		if _, err := os.Stat(cfg.PrivacyKeyPath); errors.Is(err, os.ErrNotExist) {
			log.Warn("TELEMETRY_PRIVACY_KEY_PATH names no file; the internal listener stays off until it exists",
				slog.String("path", cfg.PrivacyKeyPath))
		} else {
			if privacyKey, err = servicekey.Load(cfg.PrivacyKeyPath); err != nil {
				log.Error("the privacy key is unusable", slog.Any("error", err))
				return 1
			}
			internalHandlers = api.SubjectHandlers(api.SubjectDeps{Store: db, Logs: logs, HMACKey: key, Logger: log})
		}
	}

	srv := server.New(cfg, server.Deps{
		InternalHandlers: internalHandlers,
		InternalKey:      privacyKey,
		Handlers: api.Handlers(api.Deps{
			Store: db, Limiter: &timeboxed{inner: lim, timeout: cfg.ValkeyTimeout}, Logs: logs, Schema: sch, HMACKey: key,
			Limits: api.Limits{
				BatchMaxBytes: cfg.BatchMaxBytes, BatchMaxEvents: cfg.BatchMaxEvents,
				CrashReportMax: cfg.CrashReportMax, CrashLogMax: cfg.CrashLogMax, CrashBodyMax: cfg.CrashBodyMax,
				GroupEventCap: cfg.GroupEventCap, MaxConcurrentUploads: cfg.UploadSlots, MaxConcurrentBatches: cfg.BatchSlots,
				BodyReadTimeout: cfg.BodyReadTimeout, KeepFirst: cfg.KeepFirstEvents, PerPlayerCap: cfg.PerPlayerGroupEvents,
				GroupLogCap: cfg.GroupLogCap, RegressionMinPlayers: cfg.RegressionMinPlayers,
			},
			Versions: versions, Metrics: m, Logger: log,
		}),
		Verifier:      verifier,
		StaffVerifier: staffVerifier,
		Ready:         readyCheck(db, lim, logs, verifier, staffVerifier),
		Collectors:    m.Collectors(),
		Version:       version,
		Logger:        log,
	})
	srv.SetReady(true)

	if err := srv.Run(ctx); err != nil {
		log.Error("listener stopped with an error", slog.Any("error", err))
		return 1
	}
	log.Info("shutdown complete")
	return 0
}

func newVerifier(file, url, issuer, audience string, cfg config.Config, staff bool) *auth.Verifier {
	switch {
	case staff && file != "":
		return auth.NewStaffFileVerifier(file, issuer, audience, cfg.JWTClockSkew)
	case staff:
		return auth.NewStaffVerifier(url, issuer, audience, cfg.JWKSRefresh, cfg.JWTClockSkew)
	case file != "":
		return auth.NewPlayerFileVerifier(file, issuer, audience, cfg.JWTClockSkew)
	default:
		return auth.NewPlayerVerifier(url, issuer, audience, cfg.JWKSRefresh, cfg.JWTClockSkew)
	}
}

// timeboxed bounds a limiter call, so a hung Valkey is a 503 and not a request that holds a connection.
type timeboxed struct {
	inner   limiter.Limiter
	timeout time.Duration
}

func (t *timeboxed) Allow(ctx context.Context, scope limiter.Scope, player string, units int) (limiter.Verdict, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.inner.Allow(ctx, scope, player, units)
}

// readyCheck is the dependency half of /readyz: Postgres and Valkey answer, the log volume is there and
// both key sets have loaded.
func readyCheck(db *store.DB, lim *limiter.Valkey, logs *logstore.Store, verifier, staffVerifier *auth.Verifier) func(context.Context) error {
	return func(ctx context.Context) error {
		var errs []error
		if err := db.Ready(ctx); err != nil {
			errs = append(errs, fmt.Errorf("postgres: %w", err))
		}
		if err := lim.Ping(ctx); err != nil {
			errs = append(errs, fmt.Errorf("valkey: %w", err))
		}
		if err := logs.Ready(); err != nil {
			errs = append(errs, err)
		}
		if !verifier.Ready(ctx) {
			errs = append(errs, fmt.Errorf("no player key set yet (reading %s)", verifier.Source()))
		}
		if !staffVerifier.Ready(ctx) {
			errs = append(errs, fmt.Errorf("no staff key set yet (reading %s)", staffVerifier.Source()))
		}
		return errors.Join(errs...)
	}
}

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
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))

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
