// Command fleet is otomo's regions service (design/40-regions-and-topology.md).
//
// One binary with both ends of the regional link:
//
//   - On a control plane, `serve` runs the fleet CA, the staff API the console's Fleet page uses
//     (/api/admin/fleet, through gateway_dev) and the mutual-TLS link listener regions connect out to.
//     `migrate` applies its schema; `genca` creates its CA once.
//   - On a region host, `agent` enrols with a one-time token (the first time), then keeps the link:
//     heartbeats with the region's versions, health and capacity, renews its certificate at two thirds
//     of its life, and keeps the player key set a regional gateway verifies tokens with. `enroll` does
//     only the enrolment, for a host that wants to check the token before starting anything.
//
// A single-region install runs none of it: with no fleet service and no agent, everything is local, as
// it always was.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/fleet/internal/agent"
	"github.com/otomo-live/otomo/services/fleet/internal/api"
	"github.com/otomo-live/otomo/services/fleet/internal/auth"
	"github.com/otomo-live/otomo/services/fleet/internal/config"
	"github.com/otomo-live/otomo/services/fleet/internal/federation"
	"github.com/otomo-live/otomo/services/fleet/internal/link"
	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/server"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/migrations"
)

// version is stamped by the Docker build with -X main.version=${GIT_SHA}.
var version = "dev"

const (
	bootTimeout = 5 * time.Second

	usage = `usage: fleet [command]

control plane:
  serve    run the CA, the staff API and the regional link listener (default)
  migrate  apply the embedded database migrations
  genca    create the fleet CA in -dir (refuses to overwrite one)

region:
  agent    enrol once with FLEET_AGENT_TOKEN, then heartbeat and renew until stopped
  enroll   enrol with FLEET_AGENT_TOKEN and exit

member control plane (console federation, design/48):
  federate enrol this control plane with a console using a one-time federation token

hosts of one stack (design/48):
  hop-ca   create the hop CA in -dir (refuses to overwrite one)
  hop-cert issue one host's hop key and certificate from the hop CA
  hop      run the cross-host TLS hop for this host (-config)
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
	case "genca":
		return runGenCA(args[1:])
	case "agent":
		return runAgent(args[1:], false)
	case "enroll":
		return runAgent(args[1:], true)
	case "federate":
		return runFederate(args[1:])
	case "hop-ca":
		return runHopCA(args[1:])
	case "hop-cert":
		return runHopCert(args[1:])
	case "hop":
		return runHop(args[1:])
	default:
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
}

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
	log.Info("fleet starting", slog.String("version", version), slog.String("jurisdiction", cfg.Jurisdiction),
		slog.String("link_addr", cfg.LinkAddr), slog.String("link_url", cfg.LinkPublicURL))

	ca, err := pki.LoadCA(cfg.CACertFile, cfg.CAKeyFile, cfg.CAExtraBundleFile)
	if err != nil {
		log.Error("cannot load the fleet CA; create it once with `fleet genca` (deploy/scripts/generate-secrets.sh does)", slog.Any("error", err))
		return 1
	}
	log.Info("fleet CA loaded", slog.String("pin", ca.Pin()), slog.Time("not_after", ca.Cert.NotAfter))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	verifier := newStaffVerifier(cfg)
	verifier.Start(ctx)

	bootCtx, cancelBoot := context.WithTimeout(ctx, bootTimeout)
	db, err := store.NewPG(bootCtx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		cancelBoot()
		log.Error("postgres unusable at startup", slog.Any("error", err))
		return 1
	}
	defer db.Close()
	if err := db.Migrated(bootCtx); err != nil {
		cancelBoot()
		log.Error("the fleet schema is not ready", slog.Any("error", err))
		return 1
	}
	cancelBoot()

	lk, err := link.New(link.Config{
		Jurisdiction: cfg.Jurisdiction, Hosts: cfg.LinkHosts, CertLifetime: cfg.CertLifetime,
		PlayerJWKSFile: cfg.PlayerJWKSFile, Log: log,
		Callbacks:   map[string]string{"matchmaker": cfg.MatchmakerURL, "session": cfg.SessionURL},
		LocalRegion: cfg.LocalRegion, Stale: cfg.HeartbeatStale,
	}, ca, db)
	if err != nil {
		log.Error("cannot build the link listener", slog.Any("error", err))
		return 1
	}

	fed, err := newFederation(ctx, cfg, ca, db, log)
	if err != nil {
		log.Error("console federation is misconfigured", slog.Any("error", err))
		return 1
	}

	srv := server.New(server.Config{
		ListenAddr: cfg.ListenAddr, LinkAddr: cfg.LinkAddr, MetricsAddr: cfg.MetricsAddr,
		ReadTimeout: cfg.ReadTimeout, WriteTimeout: cfg.WriteTimeout, IdleTimeout: cfg.IdleTimeout,
		ShutdownTimeout: cfg.ShutdownTimeout,
		LinkHandler:     federation.WithEnroll(fed.Console, lk.Handler()), LinkTLS: lk.TLSConfig(),
		Handlers: api.Handlers(api.Deps{
			Store: db, CA: ca, Jurisdiction: cfg.Jurisdiction, JurisdictionLabel: cfg.JurisdictionLabel,
			LocalRegion: cfg.LocalRegion, LinkURL: cfg.LinkPublicURL, Version: version,
			TokenTTL: cfg.TokenTTL, TokenMaxTTL: cfg.TokenMaxTTL,
			Stale: cfg.HeartbeatStale, Offline: cfg.HeartbeatOffline, Log: log,
			Federation: fed,
		}),
		Internal:      lk.InternalHandlers(),
		StaffVerifier: verifier,
		Ready: func(ctx context.Context) error {
			var errs []error
			if err := db.Ready(ctx); err != nil {
				errs = append(errs, fmt.Errorf("postgres: %w", err))
			}
			if !verifier.Ready(ctx) {
				errs = append(errs, fmt.Errorf("no staff key set yet (reading %s)", verifier.Source()))
			}
			return errors.Join(errs...)
		},
		Collectors: lk.Collectors(),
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

func newStaffVerifier(cfg config.Config) *auth.Verifier {
	if cfg.StaffJWKSFile != "" {
		return auth.NewStaffFileVerifier(cfg.StaffJWKSFile, cfg.StaffIssuer, cfg.StaffAudience, cfg.JWTClockSkew)
	}
	return auth.NewStaffVerifier(cfg.StaffJWKSURL, cfg.StaffIssuer, cfg.StaffAudience, cfg.JWKSRefresh, cfg.JWTClockSkew)
}

func runGenCA(args []string) int {
	flags := flag.NewFlagSet("genca", flag.ContinueOnError)
	dir := flags.String("dir", "/run/secrets/fleet", "directory to write ca.key (0600) and ca.crt into")
	name := flags.String("name", "", `the CA's common name (default "otomo fleet CA <FLEET_JURISDICTION>")`)
	if code := parse(flags, args); code >= 0 {
		return code
	}
	if *name == "" {
		j := os.Getenv("FLEET_JURISDICTION")
		if j == "" {
			j = "default"
		}
		*name = "otomo fleet CA " + j
	}
	if err := pki.GenerateCA(*dir, *name, time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, "genca:", err)
		return 1
	}
	ca, err := pki.LoadCA(*dir+"/"+pki.CertFile, *dir+"/"+pki.KeyFile, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, "genca: wrote a CA that does not load:", err)
		return 1
	}
	fmt.Printf("wrote %s/%s and %s/%s\npin %s\n", *dir, pki.KeyFile, *dir, pki.CertFile, ca.Pin())
	return 0
}

func runAgent(args []string, enrolOnly bool) int {
	flags := flag.NewFlagSet("agent", flag.ContinueOnError)
	if code := parse(flags, args); code >= 0 {
		return code
	}
	cfg, err := config.LoadAgent()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	tok := cfg.Token
	if tok == "" {
		if tok, err = agent.TokenFromFile(cfg.TokenFile); err != nil {
			log.Error("cannot read the enrolment token file", slog.Any("error", err))
			return 1
		}
	}
	probes, err := agent.ParseProbes(cfg.Probes)
	if err != nil {
		log.Error("FLEET_AGENT_PROBES is invalid", slog.Any("error", err))
		return 1
	}
	allocatorKey, err := agent.ReadKeyFile(cfg.AllocatorKeyFile)
	if err != nil {
		log.Error("FLEET_AGENT_ALLOCATOR_KEY_FILE cannot be read", slog.Any("error", err))
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	acfg := agent.Config{
		ControlURL: cfg.ControlURL, Token: tok, Node: cfg.Node, Region: cfg.Region, StateDir: cfg.StateDir, Version: version,
		Probes: probes, HeartbeatInterval: cfg.HeartbeatInterval, JWKSFile: cfg.JWKSFile, JWKSInterval: cfg.JWKSInterval, Log: log,
		AllocatorURL: cfg.AllocatorURL, AllocatorKey: allocatorKey,
	}
	a, err := agent.New(ctx, acfg)
	if err != nil {
		log.Error("cannot start the region agent", slog.Any("error", err))
		return 1
	}
	if enrolOnly {
		fmt.Printf("enrolled as %s; certificate valid until %s\n", a.State().Identity, a.State().Cert.NotAfter.Format(time.RFC3339))
		return 0
	}
	go serveAgentHealth(ctx, cfg.MetricsAddr, a, cfg.HeartbeatInterval, log)
	// The relay (design/43 §6): the control plane's calls to this region's Allocator, and
	// the Allocator's callbacks back. Off unless FLEET_AGENT_ALLOCATOR_URL is set.
	if cfg.AllocatorURL != "" {
		go func() { _ = a.RunRelay(ctx) }()
		log.Info("relaying the control plane's calls to the region's allocator", slog.String("allocator_url", cfg.AllocatorURL))
	}
	if cfg.CallbackAddr != "" {
		go serveCallbacks(ctx, cfg.CallbackAddr, a, log)
	}
	if err := a.Run(ctx); err != nil {
		log.Error("agent stopped with an error", slog.Any("error", err))
		return 1
	}
	return 0
}

// serveAgentHealth is the agent's own /healthz and /readyz: ready once the control plane has accepted a
// heartbeat within three intervals.
// serveCallbacks takes the region's Allocator's callbacks and relays them over the link.
func serveCallbacks(ctx context.Context, addr string, a *agent.Agent, log *slog.Logger) {
	srv := &http.Server{Addr: addr, Handler: a.CallbackHandler(), ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Error("the agent's callback listener is not available; the allocator's callbacks wait in its outbox", slog.Any("error", err))
		return
	}
	log.Info("relaying the allocator's callbacks", slog.String("addr", ln.Addr().String()))
	go func() { <-ctx.Done(); _ = srv.Close() }()
	_ = srv.Serve(ln)
}

func serveAgentHealth(ctx context.Context, addr string, a *agent.Agent, interval time.Duration, log *slog.Logger) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", api.Healthz)
	mux.Handle("GET /readyz", api.Readyz(func(context.Context) error {
		last := a.LastHeartbeat()
		if last.IsZero() {
			return errors.New("no heartbeat accepted yet")
		}
		if age := time.Since(last); age > 3*interval {
			return fmt.Errorf("the last accepted heartbeat was %s ago", age.Round(time.Second))
		}
		return nil
	}))
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Warn("the agent's health listener is not available", slog.Any("error", err))
		return
	}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	_ = srv.Serve(ln)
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
