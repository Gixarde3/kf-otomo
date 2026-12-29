// Command ops is the Otomo ops gate service (design/25-ops-gates.md): it owns the
// maintenance state, caches each channel's update gate, and serves both to the
// enforcers (gateway, auth, session) as one snapshot.
//
// One binary, two commands. serve runs the HTTP service; migrate applies the embedded
// goose migrations. Migrations are a separate one-shot step, as in every other service,
// so a schema change is a deliberate act with its own exit code.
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

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/config"
	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/reconcile"
	"github.com/otomo-live/otomo/services/ops/internal/server"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
	"github.com/otomo-live/otomo/services/ops/migrations"
)

// version is stamped by the Docker build with -X main.version=${GIT_SHA}.
var version = "dev"

const (
	// bootTimeout bounds the start-up probes that can hang on a network problem.
	bootTimeout = 5 * time.Second

	usage = `usage: ops [command]

commands:
  serve    run the HTTP service (default)
  migrate  apply the embedded database migrations
`
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run dispatches the first argument to a subcommand and returns the exit code. No
// arguments means serve; anything unrecognised prints the usage and returns 2.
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

// runServe runs the HTTP service until the process is signalled.
//
// Startup is fail-fast: configuration, the service keys, Postgres and a first snapshot
// build are checked before the readiness flag is set, so a misconfigured container (or
// one whose database was never migrated) dies with one specific message.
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
	log.Info("ops starting",
		slog.String("version", version),
		slog.String("listen_addr", cfg.ListenAddr),
		slog.String("internal_addr", cfg.InternalAddr),
		slog.String("metrics_addr", cfg.MetricsAddr),
	)

	keys, err := servicekey.LoadKeys(cfg.ServiceKeyPaths)
	if err != nil {
		log.Error("cannot load the service keys", slog.Any("error", err))
		return 1
	}

	// The maintenance API's own key set. Absent is a service that still serves the
	// snapshot and refuses every admin call, which is the failure mode §15 asks for:
	// the enforcers must keep working when the console cannot reach ops.
	var adminKeys *servicekey.Keys
	if len(cfg.AdminKeyPaths) == 0 {
		log.Warn("the maintenance API is disabled: OPS_ADMIN_KEY_PATHS is not set")
	} else if adminKeys, err = servicekey.LoadKeys(cfg.AdminKeyPaths); err != nil {
		log.Error("cannot load the admin service keys", slog.Any("error", err))
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bootCtx, cancelBoot := context.WithTimeout(ctx, bootTimeout)
	defer cancelBoot()
	db, err := store.NewPool(bootCtx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		log.Error("postgres unusable at startup", slog.Any("error", err))
		return 1
	}
	defer db.Close()

	// A sequence left at or below a stored revision (a row written by hand, a restore)
	// would hand out a revision the enforcers refuse as older than the one they hold. Every
	// write corrects it as it takes its revision; doing it here as well puts it in the log.
	if adv, err := db.AdvanceRevision(bootCtx); err != nil {
		log.Error("cannot check the snapshot revision sequence (has ops migrate run?)", slog.Any("error", err))
		return 1
	} else if adv.Advanced {
		log.Warn("the snapshot revision sequence was behind a stored or enforcer-held revision; advanced it",
			slog.Int64("sequence_next", adv.Next), slog.Int64("highest_revision", adv.Floor),
			slog.Int64("next_revision", adv.Floor+1))
	}

	builder := snapshot.NewBuilder(db, log, nil)
	if err := builder.Rebuild(bootCtx); err != nil {
		log.Error("cannot build the first snapshot", slog.Any("error", err))
		return 1
	}
	cancelBoot()
	go builder.Run(ctx, snapshot.RebuildInterval)

	// The update cache. Patch may be down when ops starts: readiness does not
	// wait for it, because the enforcers keep working from the last good policy (§15).
	collectors := builder.Collectors()
	if cfg.PatchKeyPath == "" {
		log.Warn("the update reconciler is disabled: OPS_PATCH_KEY_PATH is not set")
	} else {
		key, err := servicekey.ReadKey(cfg.PatchKeyPath)
		if err != nil {
			log.Error("cannot read the Patch key", slog.Any("error", err))
			return 1
		}
		patch := &reconcile.Client{BaseURL: cfg.PatchURL, Key: key, HTTP: &http.Client{}}
		reconciler := reconcile.New(patch, db, builder.Rebuild, cfg.ReconcileInterval, cfg.RetryBackoffMax, log)
		// One copy of ops reconciles at a time; the others wait for the lock
		// (design/38-replica-audit.md, ops). The holder keeps one pool connection.
		reconciler.Exclusive = func(ctx context.Context, fn func(context.Context)) (bool, error) {
			return db.TryExclusive(ctx, store.ReconcileLockKey, fn)
		}
		collectors = append(collectors, reconciler.Collectors()...)
		go reconciler.Run(ctx)
	}

	requests := api.NewSnapshotRequests()
	writes := api.NewAdminWrites()
	// Which revision each polling enforcer holds, for the status route: shared through
	// Postgres, so every copy of ops reports every copy's polls.
	seen := enforcers.NewShared(db, log)
	go seen.Run(ctx)
	ahead := api.NewAheadWatch(builder.Current, seen, log)
	go ahead.Run(ctx, api.AheadCheckEvery)
	// The admin API (OG-2, OG-9, OG-10, §13) sits on the internal listener beside the
	// snapshot: the public listener still serves nothing in M2 (R3), and adding it there
	// would make a player-reachable address answer operator routes. The one route in is
	// gateway_dev's /api/admin/ops/ prefix, which verifies the staff token and presents
	// the key for the caller's role. internal/api/routes.go is the table.
	internal := api.Mux(api.Routes(api.Deps{
		Snapshot: api.SnapshotDeps{Keys: keys, Current: builder.Current, Requests: requests, Logger: log, Enforcers: seen},
		Maintenance: api.MaintenanceDeps{
			Keys:                 adminKeys,
			Store:                db,
			Rebuilt:              builder.Rebuild,
			Log:                  log,
			RequirePreconditions: cfg.RequirePreconditions,
			Current:              builder.Current,
		},
		UpdateGate: api.UpdateGateDeps{Keys: adminKeys, Store: db, Cache: db, Rebuilt: builder.Rebuild, Log: log},
		Read: api.ReadDeps{Keys: adminKeys, Current: builder.Current, Audit: db, Log: log, Enforcers: seen,
			ExpectedApply: api.ExpectedApply(cfg.EnforcerRefresh)},
		Writes: writes,
	}))
	collectors = append(collectors, writes.Collector(), ahead.Collector())
	collectors = append(collectors, api.MaintenanceGauges(builder.Current, nil)...)

	srv := server.New(cfg, server.Deps{
		Internal:   internal,
		Ready:      readyCheck(db, builder),
		Collectors: append(collectors, requests),
		Version:    version,
		Logger:     log,
	})
	srv.SetReady(true)

	if err := srv.Run(ctx); err != nil {
		log.Error("listener stopped with an error", slog.Any("error", err))
		return 1
	}
	log.Info("shutdown complete")
	return 0
}

// readyCheck is the dependency half of /readyz: Postgres answers and a snapshot has been
// built. A snapshot that has merely aged keeps the service ready; serving the last good
// policy is the failure mode the enforcers are built for (02-ops-gates §15).
func readyCheck(db *store.DB, builder *snapshot.Builder) func(context.Context) error {
	return func(ctx context.Context) error {
		var errs []error
		if err := db.Ready(ctx); err != nil {
			errs = append(errs, err)
		}
		if _, ok := builder.Current(); !ok {
			errs = append(errs, errors.New("no snapshot has been built yet"))
		}
		return errors.Join(errs...)
	}
}

// runMigrate applies the embedded goose migrations and returns. Applying them twice is
// a no-op: goose records applied versions in its own table.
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

// parse parses a subcommand's flags. It returns -1 to carry on, 0 for -h, 2 for a bad
// flag or a stray argument.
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

// newLogger is the process-wide JSON logger, on stdout.
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}
