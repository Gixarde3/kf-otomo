// Command ai_egress is the Otomo AI egress service (design/45-ai-features.md): the one container that
// holds model-provider keys and the one path by which any text leaves the deployment for a model.
//
// Every AI feature, player-facing (chat translation) or staff-facing (localization drafts), calls
// this service, which applies the master switch, the kill switch, the feature's policy, the allowed
// models and the daily budgets, removes personal details from the text, makes the call, and writes a
// usage record. It is optional (compose profile `ai`) and off by default.
//
// One binary, two commands: serve runs the HTTP service; migrate applies the embedded migrations.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/ai_egress/internal/api"
	"github.com/otomo-live/otomo/services/ai_egress/internal/auth"
	"github.com/otomo-live/otomo/services/ai_egress/internal/config"
	"github.com/otomo-live/otomo/services/ai_egress/internal/egress"
	"github.com/otomo-live/otomo/services/ai_egress/internal/policy"
	"github.com/otomo-live/otomo/services/ai_egress/internal/provider"
	"github.com/otomo-live/otomo/services/ai_egress/internal/server"
	"github.com/otomo-live/otomo/services/ai_egress/internal/servicekey"
	"github.com/otomo-live/otomo/services/ai_egress/internal/store"
	"github.com/otomo-live/otomo/services/ai_egress/migrations"
)

// version is stamped by the Docker build with -X main.version=${GIT_SHA}.
var version = "dev"

const (
	bootTimeout = 5 * time.Second
	usage       = `usage: ai_egress [command]

commands:
  serve    run the HTTP service (default)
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

func parse(flags *flag.FlagSet, args []string) int {
	flags.SetOutput(os.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	return -1
}

func runServe(args []string) int {
	if code := parse(flag.NewFlagSet("serve", flag.ContinueOnError), args); code >= 0 {
		return code
	}
	cfg, err := config.Load(config.ModeServe)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	log.Info("ai_egress starting", slog.String("version", version), slog.Bool("enabled", cfg.Enabled))

	pol, err := policy.Load(cfg.PolicyFile)
	if err != nil {
		log.Error("cannot load the AI policy", slog.Any("error", err))
		return 1
	}
	clients := map[policy.Owner]provider.Client{}
	for owner, p := range map[policy.Owner]config.Provider{policy.OwnerDeployment: cfg.Deployment, policy.OwnerTeam: cfg.Team} {
		key, err := config.ReadKey(p.KeyFile)
		if err != nil {
			log.Error("cannot read a provider key", slog.String("owner", string(owner)), slog.Any("error", err))
			return 1
		}
		c, err := provider.New(provider.Config{Kind: p.Kind, BaseURL: p.URL, Key: key, Timeout: cfg.Timeout, ResponseFormat: p.ResponseFormat})
		if err != nil {
			log.Error("cannot configure a provider", slog.String("owner", string(owner)), slog.Any("error", err))
			return 1
		}
		if c != nil {
			clients[owner] = c
		}
	}
	var keys *servicekey.Keys
	if cfg.ChatKeyFile != "" {
		if keys, err = servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleChat: cfg.ChatKeyFile}); err != nil {
			log.Error("cannot load the service keys", slog.Any("error", err))
			return 1
		}
	} else {
		log.Warn("AI_EGRESS_CHAT_KEY_FILE is not set: the internal listener refuses every call")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var staff *auth.Verifier
	if cfg.StaffJWKSFile != "" {
		staff = auth.NewStaffFileVerifier(cfg.StaffJWKSFile, cfg.StaffIssuer, cfg.StaffAudience, cfg.JWTClockSkew)
	} else {
		staff = auth.NewStaffVerifier(cfg.StaffJWKSURL, cfg.StaffIssuer, cfg.StaffAudience, cfg.JWKSRefresh, cfg.JWTClockSkew)
	}
	staff.Start(ctx)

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
		log.Error("the schema is not ready", slog.Any("error", err))
		return 1
	}
	cancelBoot()

	// Retention (design/41 §6): the usage record and the budget days name staff members.
	if cfg.RetentionUsage > 0 {
		go func() {
			t := time.NewTicker(cfg.RetentionSweep)
			defer t.Stop()
			for {
				if removed, ran, err := db.SweepRetention(ctx, cfg.RetentionUsage, time.Now()); err != nil && ctx.Err() == nil {
					log.Warn("retention sweep failed", slog.Any("error", err))
				} else if ran && (removed["ai_usage"] > 0 || removed["ai_budget_daily"] > 0) {
					log.Info("retention sweep", slog.Any("removed", removed))
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}

	gw := &egress.Gateway{Enabled: cfg.Enabled, Policy: pol, Clients: clients, Store: db, Log: log}
	srv := server.New(cfg, server.Deps{
		Handlers:      api.Handlers(api.Deps{Gateway: gw, Store: db}),
		StaffVerifier: staff,
		Keys:          keys,
		Ready: func(ctx context.Context) error {
			var errs []error
			if err := db.Ready(ctx); err != nil {
				errs = append(errs, fmt.Errorf("postgres: %w", err))
			}
			if !staff.Ready(ctx) {
				errs = append(errs, fmt.Errorf("no staff key set yet (reading %s)", staff.Source()))
			}
			return errors.Join(errs...)
		},
		Version: version,
		Logger:  log,
	})
	srv.SetReady(true)
	if err := srv.Run(ctx); err != nil {
		log.Error("listener stopped with an error", slog.Any("error", err))
		return 1
	}
	log.Info("shutdown complete")
	return 0
}

func runMigrate(args []string) int {
	if code := parse(flag.NewFlagSet("migrate", flag.ContinueOnError), args); code >= 0 {
		return code
	}
	cfg, err := config.Load(config.ModeMigrate)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open the database:", err)
		return 1
	}
	defer db.Close()
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := goose.Up(db, "."); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		return 1
	}
	return 0
}
