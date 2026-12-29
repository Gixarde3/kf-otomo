// Command economy is the Otomo economy service (design/24-economy-and-session-behaviours.md):
// it owns value — the ledger, the balances derived from it, and the rules that decide what a
// reward class is worth.
//
// One binary, two commands. serve runs the HTTP service; migrate applies the embedded goose
// migrations. Migrations are a separate one-shot step, as in every other service, so a schema
// change is a deliberate act with its own exit code.
//
// # Where the value rules live, and who may change them (decision T4)
//
// Every amount, every currency and every ceiling belongs to the economy and is read by the
// economy, from the `economy.rules` namespace that design/24 §2.1 assigns to this service. A
// caller — a game server, a client, a game's own adapter — may name a *class* and a match; it
// may not name a number, and it cannot raise a ceiling. The enforcement point is therefore the
// transaction in internal/store: the budget check and the class lookup happen inside the same
// transaction as the entries, so there is no window in which a caller's number could win.
//
// The namespace loader is internal/configsource: the four documents arrive as one release bundle
// from Config, are validated as one set, and are swapped in atomically, so a published release
// reaches a running service without a restart and is never half-applied. ECONOMY_CURRENCIES,
// ECONOMY_ITEMS, ECONOMY_REWARD_CLASSES and ECONOMY_BUDGET_CEILINGS remain, for local development
// and the unit tests; a deployment sets one source or the other, never both.
//
// # What is not here
//
// What exists: the skeleton (EC-B1), the ledger with its idempotent grant and spend primitives
// (EC-B2), inventory and its item journal (EC-B3), the config-driven rule set (EC-B4), the player
// surface — wallet, inventory, shop, gacha, tasks (EC-B5…B7) — and the small staff surface
// (part of EC-B8). What does not exist yet is the admin UI page in front of those staff routes, and
// the reconciliation *repair*: the route reports a corrupted cache, an operator decides.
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

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/config"
	"github.com/otomo-live/otomo/services/economy/internal/configsource"
	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/metrics"
	"github.com/otomo-live/otomo/services/economy/internal/players"
	"github.com/otomo-live/otomo/services/economy/internal/reconciler"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/server"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/migrations"
)

// version is stamped by the Docker build with -X main.version=${GIT_SHA}.
var version = "dev"

const (
	// bootTimeout bounds the start-up probes that can hang on a network problem.
	bootTimeout = 5 * time.Second

	usage = `usage: economy [command]

commands:
  serve    run the HTTP service (default)
  migrate  apply the embedded database migrations
`
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run dispatches the first argument to a subcommand and returns the exit code. No arguments
// means serve; anything unrecognised prints the usage and returns 2.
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
// Startup is fail-fast: configuration, the rules, the service keys, the JWKS file, Postgres and
// the schema are checked before the readiness flag is set, so a misconfigured container (or one
// whose database was never migrated) dies with one specific message rather than answering 500 to
// every call.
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
	log.Info("economy starting",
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The player identity domain. Start returns immediately: the service must be able to listen
	// whether or not Auth is up, and /readyz reports 503 until a key set has loaded.
	var verifier *auth.Verifier
	if cfg.PlayerJWKSFile != "" {
		verifier = auth.NewPlayerFileVerifier(cfg.PlayerJWKSFile, cfg.PlayerIssuer, cfg.PlayerAudience, cfg.JWTClockSkew)
	} else {
		verifier = auth.NewPlayerVerifier(cfg.PlayerJWKSURL, cfg.PlayerIssuer, cfg.PlayerAudience, cfg.JWKSRefresh, cfg.JWTClockSkew)
	}
	verifier.Start(ctx)

	// The staff identity domain, for /api/admin/economy. It is a second verifier rather than a
	// mode of the first: different key set, different issuer, different audience.
	var staffVerifier *auth.Verifier
	if cfg.StaffJWKSFile != "" {
		staffVerifier = auth.NewStaffFileVerifier(cfg.StaffJWKSFile, cfg.StaffIssuer, cfg.StaffAudience, cfg.JWTClockSkew)
	} else {
		staffVerifier = auth.NewStaffVerifier(cfg.StaffJWKSURL, cfg.StaffIssuer, cfg.StaffAudience, cfg.JWKSRefresh, cfg.JWTClockSkew)
	}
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
		log.Error("the economy schema is not ready", slog.Any("error", err))
		return 1
	}
	cancelBoot()

	// The value rules: from Config's channel bundle in a deployment, from the environment for a
	// developer. Either way the service holds one atomically-swappable set, so a published release
	// reaches a running service without a restart and without ever being half-applied.
	ledgerMetrics := metrics.New()
	holder := configsource.Static(cfg.Rules)
	if cfg.RulesFromConfig() {
		client, err := configsource.New(cfg.ConfigURL, cfg.ConfigChannel, cfg.ConfigKeyPath, holder, log, ledgerMetrics)
		if err != nil {
			log.Error("cannot build the config client", slog.Any("error", err))
			return 1
		}
		// Fail fast: a service that cannot read the rules it enforces must not come up. The
		// alternative — starting with an empty rule set — would refuse every call with
		// "unknown currency" and look like a data problem rather than a deployment one.
		if err := client.Refresh(ctx); err != nil {
			log.Error("cannot load the economy rules from config", slog.Any("error", err))
			return 1
		}
		go client.Run(ctx, cfg.ConfigRefresh)
	} else {
		log.Warn("the economy rules come from the environment; a deployment reads them from config so an operator can change them without a restart")
	}
	if holder.Set() == nil {
		log.Error("no rule set loaded")
		return 1
	}

	// The ledger's own metrics, and the reconciler that keeps economy_ledger_imbalance honest.
	ledger := store.NewLedger(db, holder.Set, ledgerMetrics)
	// Entitlements pay through the ledger rather than beside it, so the store takes the ledger
	// (and the same live rule set) and no handler ever moves a balance. It is built here rather
	// than inside the api package because a claim must go through this process's ledger, not a
	// second writer of the same table.
	entitlements := store.NewEntitlements(db, holder.Set, ledger)
	// The gift box delivers campaigns into the entitlement table and opens a gift through the
	// entitlement claim, so it is built over the same two stores.
	gifts := store.NewGifts(db, holder.Set, entitlements, ledger)
	var experimentReader players.ExperimentReader
	// A mint is for a player identity knows. The question goes to Session's per-player read with
	// session_economy.key; without a session address (a developer's run on environment rules) the
	// check is skipped, and the line below says so.
	if cfg.SessionURL != "" {
		checker, err := players.New(cfg.SessionURL, cfg.SessionKeyPath, cfg.SessionTimeout)
		if err != nil {
			log.Error("cannot build the session client for player checks", slog.Any("error", err))
			return 1
		}
		entitlements.WithPlayers(checker)
		gifts.WithPlayers(checker)  // a campaign's named audience is checked before it is stored
		ledger.WithPlayers(checker) // entitlement triggers mint inside a fact report
		// design/37 §10.3: a conditional experiment's price or reward is the variant Session
		// enrolled the player in, asked behind a short cache by the shelf and the purchase alike.
		experimentReader = players.NewExperimentCache(checker, 10*time.Second)
		ledger.WithExperiments(experimentReader)
		if len(cfg.MinorSpendCaps) > 0 || cfg.Payments.MinorPurchaseCap > 0 {
			// The minors' spending caps (design/41): Session's age state behind a short cache, asked
			// only for a spend in a capped currency.
			ledger.WithMinorCaps(&store.MinorCaps{
				Caps: cfg.MinorSpendCaps, PurchaseCap: cfg.Payments.MinorPurchaseCap,
				Window: cfg.MinorSpendWindow, UnknownCapped: cfg.AgeUnknownCapped,
				Ages: players.NewAgeCache(checker, cfg.AgeStateCacheTTL),
			})
			log.Info("minor spending caps on", slog.Int("currencies", len(cfg.MinorSpendCaps)),
				slog.Duration("window", cfg.MinorSpendWindow), slog.Bool("unknown_capped", cfg.AgeUnknownCapped))
		}
	} else {
		log.Warn("ECONOMY_SESSION_URL is not set; entitlements are recorded for any player id without asking identity")
	}
	// Hooks (design/44 §3): the studio's own services, called at the economy.hooks bindings'
	// points, signed with the keys in ECONOMY_HOOK_SECRETS_DIR, audited and switchable in the
	// database.
	hookStore := store.NewHookStore(db)
	ledger.WithHooks(&hooks.Runner{Client: hooks.NewClient(), Secrets: hooks.DirSecrets(cfg.HookSecretsDir),
		Store: hookStore, Rec: ledgerMetrics})
	if n := len(holder.Set().AllHooks()); n > 0 && cfg.HookSecretsDir == "" {
		log.Warn("economy.hooks binds hooks but ECONOMY_HOOK_SECRETS_DIR is not set; every hook call fails and its on_error decides",
			slog.Int("hooks", n))
	}
	go runReconciler(ctx, db, ledgerMetrics, cfg.ReconcileInterval, log)
	go runP2PSettlement(ctx, ledger, holder.Set, log)
	go runRetention(ctx, db, cfg, holder.Set, log)

	purchaseService, err := buildPurchases(ctx, cfg.Payments, ledger, holder.Set, log)
	if err != nil {
		log.Error("cannot configure purchases", slog.Any("error", err))
		return 1
	}

	srv := server.New(cfg, server.Deps{
		Handlers: api.Handlers(api.Deps{
			Ledger:          ledger,
			Entitlements:    entitlements,
			EarlyClaims:     entitlements,
			Logger:          log,
			Claims:          db,
			Rules:           holder.Set,
			Audit:           db,
			Catalogue:       ledger,
			ExperimentFacts: db,
			Experiments:     experimentReader,
			Possessions:     ledger,
			Instances:       ledger,
			Subjects:        db,
			Purchases:       purchaseService,
			Hooks:           hookStore,
			Replay:          ledger,
			Gifts:           gifts,
		}),
		Verifier:      verifier,
		StaffVerifier: staffVerifier,
		Keys:          keys,
		Ready:         readyCheck(db, verifier, staffVerifier),
		Collectors:    ledgerMetrics.Collectors(),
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

// readyCheck is the dependency half of /readyz: Postgres answers and a player key set has
// loaded. The second half is what makes a fresh deployment's /readyz 503 until Auth's exported
// JWKS is readable, which is the honest description of a service that cannot verify anyone.
func readyCheck(db *store.DB, verifier, staffVerifier *auth.Verifier) func(context.Context) error {
	return func(ctx context.Context) error {
		var errs []error
		if err := db.Ready(ctx); err != nil {
			errs = append(errs, err)
		}
		if !verifier.Ready(ctx) {
			errs = append(errs, fmt.Errorf("no player key set yet (reading %s)", verifier.Source()))
		}
		if staffVerifier != nil && !staffVerifier.Ready(ctx) {
			errs = append(errs, fmt.Errorf("no staff key set yet (reading %s)", staffVerifier.Source()))
		}
		return errors.Join(errs...)
	}
}

// runReconciler compares every cached balance with the sum of its entries once at start-up and
// then every interval, and reports what it finds.
//
// It repairs nothing. The two candidate truths — the journal, or the cache — are not equivalent
// when one of them is broken, so the repair is an operator's decision. What this guarantees is
// that a corrupted balance is *noticed*: the gauge is set on every pass, so "no imbalance" is a
// zero rather than a missing series, and each disagreement is logged by account.
func runReconciler(ctx context.Context, db *store.DB, m *metrics.Ledger, interval time.Duration, log *slog.Logger) {
	(&reconciler.Job{Source: db, Recorder: m, Log: log}).Run(ctx, interval)
}

// runMigrate applies the embedded goose migrations and returns. Applying them twice is a no-op:
// goose records applied versions in its own table.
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

// parse parses a subcommand's flags. It returns -1 to carry on, 0 for -h, 2 for a bad flag or a
// stray argument.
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

// runP2PSettlement settles peer-hosted matches (economy.trust p2p_host): every 15 s, each match
// whose roster is recorded and which ended settle_after ago is paid once, by the policy in force
// at that moment. Reports for matches no roster ever arrived for are purged after a week.
func runP2PSettlement(ctx context.Context, ledger *store.Ledger, set func() *rules.Set, log *slog.Logger) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	lastPurge := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s := set()
		if s == nil {
			continue
		}
		due, err := ledger.DueP2PMatches(ctx, s.Trust().P2P().SettleAfter, 20)
		if err != nil {
			log.Warn("p2p settlement: cannot list due matches", slog.Any("error", err))
			continue
		}
		for _, id := range due {
			res, err := ledger.SettleP2P(ctx, s, id)
			if errors.Is(err, store.ErrP2PSettling) || errors.Is(err, store.ErrP2PSettled) {
				// Another copy has this match (design/38-replica-audit.md).
				continue
			}
			if err != nil {
				log.Warn("p2p settlement failed; retried next tick", slog.String("match_id", id.String()), slog.Any("error", err))
				continue
			}
			log.Info("p2p match settled", slog.String("match_id", id.String()), slog.String("trust", res.Trust),
				slog.Int("players_paid", len(res.Players)), slog.String("skipped", res.Skipped), slog.String("refused", res.Refused))
		}
		if time.Since(lastPurge) > 24*time.Hour {
			if n, err := ledger.PurgeStaleP2PReports(ctx, 7*24*time.Hour); err == nil && n > 0 {
				log.Info("p2p reports purged (no roster ever arrived)", slog.Int64("rows", n))
			}
			lastPurge = time.Now()
		}
	}
}

// runRetention deletes aged-out rows (internal/store/retention.go) once shortly after start-up and
// then every cfg.RetentionInterval. Every copy runs it; the advisory lock lets one sweep at a time.
func runRetention(ctx context.Context, db *store.DB, cfg config.Config, set func() *rules.Set, log *slog.Logger) {
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		policy := store.RetentionPolicy{
			Idempotency:  cfg.Retention.Idempotency,
			Budgets:      cfg.Retention.Budgets,
			MatchRecords: cfg.Retention.MatchRecords,
			BudgetFloor:  set().LongestBudgetWindow(),

			PaymentNotifications: cfg.Payments.NotificationRetention,
			OpenCheckouts:        cfg.Payments.CheckoutRetention,
		}
		deleted, ran, err := db.SweepRetention(ctx, policy)
		switch {
		case err != nil:
			log.Warn("retention sweep failed; retried next interval", slog.Any("error", err))
		case ran:
			var total int64
			attrs := []any{}
			for table, n := range deleted {
				total += n
				attrs = append(attrs, slog.Int64(table, n))
			}
			if total > 0 {
				log.Info("retention sweep deleted aged-out rows", attrs...)
			}
		}
		timer.Reset(cfg.RetentionInterval)
	}
}
