// Command matchmaker is the Otomo matchmaker (design/19-milestone-2-plan.md, phase MM): it
// owns the queue of waiting parties and the matches formed from it.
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
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/valkey-io/valkey-go"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/api"
	"github.com/otomo-live/otomo/services/matchmaker/internal/claims"
	"github.com/otomo-live/otomo/services/matchmaker/internal/config"
	"github.com/otomo-live/otomo/services/matchmaker/internal/economy"
	"github.com/otomo-live/otomo/services/matchmaker/internal/formation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/player"
	"github.com/otomo-live/otomo/services/matchmaker/internal/regions"
	"github.com/otomo-live/otomo/services/matchmaker/internal/repair"
	"github.com/otomo-live/otomo/services/matchmaker/internal/roster"
	"github.com/otomo-live/otomo/services/matchmaker/internal/rules"
	"github.com/otomo-live/otomo/services/matchmaker/internal/server"
	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/migrations"
)

// version is stamped by the Docker build with -X main.version=${GIT_SHA}.
var version = "dev"

const (
	// bootTimeout bounds the start-up probes that can hang on a network problem.
	bootTimeout = 5 * time.Second

	usage = `usage: matchmaker [command]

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
// Startup is fail-fast: configuration, the service keys, Postgres, Valkey and a first index
// rebuild are checked before the readiness flag is set, so a misconfigured container (or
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
	log.Info("matchmaker starting",
		slog.String("version", version),
		slog.String("listen_addr", cfg.ListenAddr),
		slog.String("internal_addr", cfg.InternalAddr),
		slog.String("metrics_addr", cfg.MetricsAddr),
	)

	// One key per role, both required. LoadKeys also refuses two roles that share a key file,
	// which is what keeps "the Allocator registers, a game server ends" a check rather than a
	// convention: if they held the same secret, the roles would be one caller.
	keyPaths := map[servicekey.Role]string{
		servicekey.RoleAllocator:  cfg.CallbackKeyPath,
		servicekey.RoleGameServer: cfg.GameServerKeyPath,
		servicekey.RoleChat:       cfg.ChatKeyPath,
	}
	// Patch's key is the one optional role: it arrived after the others, so a host whose secrets
	// predate it still starts, with player replay uploads refused until it is generated.
	if cfg.PatchReplayKeyPath != "" {
		keyPaths[servicekey.RolePatch] = cfg.PatchReplayKeyPath
	} else {
		log.Warn("MATCHMAKER_PATCH_REPLAY_KEY_PATH is not set; Patch cannot check a host's replay upload against the roster")
	}
	// Session's privacy worker (design/41): optional, so a host whose secrets predate it starts.
	if cfg.PrivacyKeyPath != "" {
		keyPaths[servicekey.RoleSession] = cfg.PrivacyKeyPath
	} else {
		log.Warn("MATCHMAKER_PRIVACY_KEY_PATH is not set; a player's export and erasure skip the Matchmaker")
	}
	keys, err := servicekey.LoadKeys(keyPaths)
	if err != nil {
		log.Error("cannot load the service keys", slog.Any("error", err))
		return 1
	}

	// The key this service presents to Economy, checked here so a truncated file is a start
	// that refuses rather than a match end that 401s.
	economyKey, err := servicekey.LoadClientKey(cfg.EconomyKeyPath)
	if err != nil {
		log.Error("cannot read the economy key", slog.Any("error", err))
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

	vk, err := newValkey(cfg.ValkeyURL)
	if err != nil {
		log.Error("valkey unusable at startup", slog.Any("error", err))
		return 1
	}
	defer vk.Close()

	// The index is rebuilt before the service reports ready (D-M8, MM-2): a Valkey that
	// restarted empty must never be read as an empty queue.
	queue := &store.Queue{DB: db, Index: store.NewIndex(vk, store.DefaultIndexPrefix)}
	n, err := queue.RebuildIndex(bootCtx)
	if err != nil {
		log.Error("cannot rebuild the queue index", slog.Any("error", err))
		return 1
	}
	log.Info("queue index rebuilt", slog.Int("queued_entries", n))
	cancelBoot()

	// The match registry and the claim it owes Economy. The sweep is the only caller of the
	// Economy client: a match end persists and returns, and the claim follows from the pending
	// row, so a crash between the two loses nothing.
	matches := store.NewMatches(db, economy.New(cfg.EconomyURL, economyKey, cfg.EconomyTimeout))
	sweeper := &claims.Worker{
		Sweeper:  matches,
		Interval: cfg.ClaimRetryInterval,
		Batch:    8,
		Logger:   log,
	}
	go sweeper.Run(ctx)

	// Entries leave the queue in Postgres only; the index keeps their members until this
	// prune drops them, or the next start rebuilds it.
	go pruneIndex(ctx, queue, indexPruneInterval, indexPruneMargin, log)

	// The pools (03-matchmaker §8.1): matchmaking.rules from the live release, polled from
	// Patch. Until the first good document there are none, so nothing forms and every enqueue
	// is refused; after it, a bad release keeps the last good rules in force.
	patchKey, err := servicekey.LoadClientKey(cfg.PatchKeyPath)
	if err != nil {
		log.Error("cannot read the patch key", slog.Any("error", err))
		return 1
	}
	pools := rules.NewLoader(cfg.PatchURL, cfg.RulesChannel, patchKey, cfg.RulesPollInterval, log)
	go pools.Run(ctx)

	// Formation: the lane worker that fills a match from the parties waiting in one
	// lane, whole parties to exactly the pool's match_size (R14), widening into expand_to once
	// the oldest has waited (R16) and ending its queue at max_wait (R15). It reserves a server
	// for the match through the Allocator. What a match is made of is the pool's,
	// so a game supplies it as data rather than this service growing a case per game.
	formationMetrics := formation.NewMetrics()
	// The 03-matchmaker §10 series: formation, the repair pass and the Allocator's end all write
	// them, so there is one set for the process.
	series := metrics.New()
	former, err := newWorker(cfg, db, queue.Index, pools.Current, formationMetrics, series, log)
	if err != nil {
		log.Error("cannot build the formation worker", slog.Any("error", err))
		return 1
	}
	log.Info("formation places matches through the allocator and records the players session names",
		slog.String("rules_channel", cfg.RulesChannel),
		slog.String("allocator_url", cfg.AllocatorURL),
		slog.String("session_url", cfg.SessionURL),
		slog.String("region", cfg.Region))

	// The player API: the tokens a client presents, the queue it joins, and the
	// membership Session owns. The verifier is built here rather than inside the server so its key
	// source is configuration; readiness names it, because until a key set has loaded every player
	// request is a 401 and an operator should be told why rather than reading a client's.
	sessionKey, err := servicekey.LoadClientKey(cfg.SessionKeyPath)
	if err != nil {
		log.Error("cannot read the session key", slog.Any("error", err))
		return 1
	}
	var verifier *player.Verifier
	if cfg.PlayerJWKSFile != "" {
		verifier = player.NewFileVerifier(cfg.PlayerJWKSFile, cfg.PlayerIssuer, cfg.PlayerAudience, cfg.JWTClockSkew)
	} else {
		verifier = player.NewURLVerifier(cfg.PlayerJWKSURL, cfg.PlayerIssuer, cfg.PlayerAudience, cfg.JWKSRefresh, cfg.JWTClockSkew)
	}
	verifier.Start(ctx)
	log.Info("player api listening",
		slog.String("route", api.PlayerMatchPath),
		slog.String("jwks_file", verifier.File()),
		slog.String("jwks_url", verifier.URL()),
		slog.String("issuer", cfg.PlayerIssuer))

	allocatorKey, err := servicekey.LoadClientKey(cfg.AllocatorKeyPath)
	if err != nil {
		log.Error("cannot read the allocator key", slog.Any("error", err))
		return 1
	}
	sessionClient := session.New(cfg.SessionURL, sessionKey, cfg.SessionTimeout)
	allocatorClient := allocation.New(cfg.AllocatorURL, allocatorKey, cfg.AllocatorTimeout)

	// Regions (design/43). The catalogue is always kept: it answers the probe-target route
	// with the local Allocator's proxies. With MATCHMAKER_FLEET_URL it spans every enrolled
	// region, formation chooses a region per match, and every call about a match goes to the
	// Allocator of its region (the local one, or a region's through the fleet relay).
	catalog := newCatalog(cfg, allocatorClient, log)
	go catalog.Run(ctx, cfg.RegionRefresh)
	var alloc allocatorAPI = allocatorClient
	if cfg.FleetURL != "" {
		router := newRouter(cfg, allocatorClient, allocatorKey, catalog, db)
		router.WithObserver(series)
		alloc = router
		former.Placement = formation.Placer{Allocator: router, Region: cfg.Region, Logger: log}
		former.Regions = catalog
		log.Info("matches are placed across regions through the fleet relay",
			slog.String("fleet_url", cfg.FleetURL), slog.String("default_region", cfg.Region),
			slog.Duration("widen_after", cfg.RegionWidenAfter), slog.Duration("max_latency", cfg.RegionMaxLatency))
	}
	go former.Run(ctx)

	// The repair pass (03-matchmaker §9; design/19 MM-6): it releases a server a formation that
	// did not write its match may have left reserved, and ends an active match whose server is
	// gone when its end callback never arrived.
	repairer := newRepair(cfg, db, alloc, sessionClient, series, log)
	go repairer.Run(ctx)

	// Retention (design/41 §6): every copy runs the sweep, and its advisory lock lets one sweep
	// at a time.
	go sweepRetention(ctx, db, store.Retention{
		Matches: cfg.RetentionMatches, QueueEntries: cfg.RetentionQueueEntries, MatchRecords: cfg.RetentionMatchRecords,
	}, cfg.RetentionSweepInterval, log)

	collectors := append([]prometheus.Collector{formationMetrics.Collector()}, pools.Collectors()...)
	collectors = append(collectors, series.Collectors()...)
	collectors = append(collectors, metrics.NewQueueDepth(db.QueueDepth, poolIDs(pools.Current), log))
	srv := server.New(cfg, server.Deps{
		Handlers: api.Handlers(internalDeps(matches, db, sessionClient, series, log)),
		PlayerHandlers: api.PlayerHandlers(withRegions(withRosters(playerDeps(cfg, queue, sessionClient, alloc, pools.Current),
			&roster.Builder{Players: matches, Names: sessionClient, Owned: economy.New(cfg.EconomyURL, economyKey, cfg.EconomyTimeout),
				ItemPrefix: cfg.RosterItemPrefix, Signer: alloc}), catalog, store.NewLatencies(vk, store.DefaultIndexPrefix))),
		Player:     verifier,
		Keys:       keys,
		Ready:      readyCheck(db, vk, verifier),
		Collectors: collectors,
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

// internalDeps is what the internal routes serve with: the claim registry a game server's end
// reaches, and the formed matches and Session events the Allocator's end reaches (03-matchmaker
// §7.5). It is a function so a test can check the Allocator's end is wired to both.
func internalDeps(matches *store.Matches, db *store.DB, sessions *session.Client, series *metrics.Series, log *slog.Logger) api.Deps {
	return api.Deps{Matches: matches, Placed: db, Returns: sessions, Series: series, Subjects: db, Logger: log}
}

// sweepRetention runs the retention sweep every interval until ctx ends.
func sweepRetention(ctx context.Context, db *store.DB, r store.Retention, every time.Duration, log *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			removed, ran, err := db.SweepRetention(ctx, r, time.Now())
			if err != nil {
				if ctx.Err() == nil {
					log.Warn("retention sweep failed", slog.Any("error", err))
				}
				continue
			}
			if ran {
				for table, n := range removed {
					if n > 0 {
						log.Info("retention sweep", slog.String("table", table), slog.Int64("rows", n))
					}
				}
			}
		}
	}
}

// newRepair builds the repair pass serve runs. It is a function so a test can check it works from
// the service's own store, Allocator client, Session client and series, on the configured timings.
func newRepair(cfg config.Config, db repair.Store, allocator repair.Allocator, sessions *session.Client, series *metrics.Series, log *slog.Logger) *repair.Worker {
	return &repair.Worker{
		Store:     db,
		Allocator: allocator,
		Returns:   sessions,
		Interval:  cfg.RepairInterval,
		MinAge:    cfg.RepairMinAge,
		Batch:     100,
		Metrics:   series,
		Logger:    log,
		Exclusive: exclusive(db),
	}
}

// exclusive is the repair pass's lock: one copy of the Matchmaker runs a pass at a time
// when the store can lock (the service's *store.DB always can; a test's fake need not).
func exclusive(db repair.Store) func(context.Context, func(context.Context)) (bool, error) {
	l, ok := db.(interface {
		TryExclusive(ctx context.Context, key int64, fn func(context.Context)) (bool, error)
	})
	if !ok {
		return nil
	}
	return func(ctx context.Context, fn func(context.Context)) (bool, error) {
		return l.TryExclusive(ctx, store.RepairLockKey, fn)
	}
}

// poolIDs names the pools the rules in force define, so matchmaker_queue_depth has a series for
// each, at zero when nobody waits there. Before the first rules have loaded it names none.
func poolIDs(current func() *rules.Rules) func() []string {
	return func() []string {
		r := current()
		if r == nil {
			return nil
		}
		ids := make([]string, 0, len(r.Pools))
		for id := range r.Pools {
			ids = append(ids, id)
		}
		return ids
	}
}

// playerDeps is what the player routes serve with: the queue, Session for the roster
// and for the party's moves (R3, R9), the Allocator for a reconnecting player's credential, and
// the rules and wait override queue_timeout_at is read from. It is a function so a test can check
// each is the service's own.
func playerDeps(cfg config.Config, queue *store.Queue, sessions *session.Client, allocator api.TicketMinter, pools func() *rules.Rules) api.PlayerDeps {
	return api.PlayerDeps{
		Queue:   queue,
		Roster:  sessions,
		Rules:   pools,
		States:  sessions,
		Tickets: allocator,
		MaxWait: cfg.QueueMaxWait,
	}
}

// newWorker builds the formation worker serve runs: the lane policy, the queue it works from, and
// the two interfaces formation reaches outside Postgres through.
//
// It is a function rather than a literal in runServe because the placement and the roster it wires
// are the difference between a playable match and a row nothing can join or no claim can be built
// from: a test builds this same worker and drives it at a fake Allocator and a fake Session, which
// is only a real proof if the wiring is the production wiring and not a copy of it. Both keys are
// read here, so a missing or truncated allocator_matchmaker.key or session_matchmaker.key stops
// the start rather than the lane's first match.
func newWorker(cfg config.Config, db *store.DB, wakes formation.Wakes, pools func() *rules.Rules, attempts *formation.Metrics, series *metrics.Series, log *slog.Logger) (*formation.Worker, error) {
	allocatorKey, err := servicekey.LoadClientKey(cfg.AllocatorKeyPath)
	if err != nil {
		return nil, fmt.Errorf("cannot read the allocator key: %w", err)
	}

	sessionKey, err := servicekey.LoadClientKey(cfg.SessionKeyPath)
	if err != nil {
		return nil, fmt.Errorf("cannot read the session key: %w", err)
	}

	sessionClient := session.New(cfg.SessionURL, sessionKey, cfg.SessionTimeout)
	return &formation.Worker{
		Queue: db,
		// Placer is the real placement: one reservation for the whole match, released again if the
		// match is not written. Unplaced is what this replaces, and the difference is a match in
		// status active with a descriptor rather than one left reserving forever.
		Placement: formation.Placer{
			Allocator: allocation.New(cfg.AllocatorURL, allocatorKey, cfg.AllocatorTimeout).WithObserver(series),
			Region:    cfg.Region,
			Logger:    log,
		},
		// Roster is the real one: each claimed party's members are read from Session's internal
		// roster route, so a formed match records exactly the players that were in its parties.
		// Session owns membership; a queue entry carries no player identity.
		Roster:   formation.SessionRoster{Client: sessionClient},
		Timeouts: formation.SessionTimeouts{Client: sessionClient},
		// Found moves a written match's parties queued → matched in Session (§4 step 7).
		Found:     formation.SessionMatches{Client: sessionClient},
		Rules:     pools,
		MaxWait:   cfg.QueueMaxWait,
		Wakes:     wakes,
		Debounce:  cfg.FormationDebounce,
		ClaimTTL:  cfg.FormationClaimTTL,
		LaneLimit: 64,
		Metrics:   attempts,
		Series:    series,
		Logger:    log,
	}, nil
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

// newValkey opens the client the queue index uses. As in Session, the client-side cache
// is off: every read must see the sorted set as it is now.
func newValkey(url string) (valkey.Client, error) {
	opt, err := valkey.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse MATCHMAKER_VALKEY_URL: %w", err)
	}
	// A URL with ?master_set= names Valkey Sentinels (its host and every &addr=), which share
	// the servers' credentials: the client asks them for the primary and follows a failover
	// (design/46 §5).
	if opt.Sentinel.MasterSet != "" && opt.Sentinel.Password == "" {
		opt.Sentinel.Username, opt.Sentinel.Password = opt.Username, opt.Password
	}
	opt.DisableCache = true
	vk, err := valkey.NewClient(opt)
	if err != nil {
		return nil, fmt.Errorf("create valkey client: %w", err)
	}
	return vk, nil
}

// readyCheck is the dependency half of /readyz: Postgres answers, Valkey answers, and the player
// API has a key set to verify tokens with. A service that cannot verify a player is not ready to
// accept one, and saying so is more honest than a 200 and a 401 on every call.
func readyCheck(db *store.DB, vk valkey.Client, verifier *player.Verifier) func(context.Context) error {
	return func(ctx context.Context) error {
		var errs []error
		if err := db.Ready(ctx); err != nil {
			errs = append(errs, err)
		}
		if err := vk.Do(ctx, vk.B().Ping().Build()).Error(); err != nil {
			errs = append(errs, fmt.Errorf("valkey unreachable: %w", err))
		}
		if verifier != nil && !verifier.Ready(ctx) {
			source := verifier.File()
			if source == "" {
				source = verifier.URL()
			}
			errs = append(errs, fmt.Errorf("no player jwks has loaded from %s: every player token is refused", source))
		}
		return errors.Join(errs...)
	}
}

// allocatorAPI is the Allocator as the repair pass, the ticket route and the roster builder
// use it: *allocation.Client for one region, *allocation.Router across regions.
type allocatorAPI interface {
	repair.Allocator
	api.TicketMinter
	api.HostTicketMinter
	roster.Signer
}

var (
	_ allocatorAPI = (*allocation.Client)(nil)
	_ allocatorAPI = (*allocation.Router)(nil)
)

// newCatalog is the region catalogue: the local region's proxies from the local Allocator,
// and with the fleet every enrolled region's (design/43 §5).
func newCatalog(cfg config.Config, local *allocation.Client, log *slog.Logger) *regions.Catalog {
	return regions.NewCatalog(regions.CatalogConfig{
		Local: cfg.Region, FleetURL: cfg.FleetURL,
		LocalProxies: func(ctx context.Context) ([]allocation.Proxy, error) { return local.Proxies(ctx, "") },
		WidenAfter:   cfg.RegionWidenAfter, MaxLatency: int(cfg.RegionMaxLatency / time.Millisecond),
		Timeout: cfg.AllocatorTimeout, Logger: log,
	})
}

// newRouter routes every Allocator call to the Allocator of its region: the local one for
// the control plane's own region, each enrolled region's through the fleet relay.
func newRouter(cfg config.Config, local *allocation.Client, key string, catalog *regions.Catalog, db *store.DB) *allocation.Router {
	r := allocation.NewRouter(local, cfg.Region, cfg.FleetURL, key, cfg.AllocatorTimeout)
	r.Remote = catalog.Remote
	r.Remotes = catalog.Remotes
	r.RegionOf = db.MatchRegion
	return r
}

// withRegions adds the region catalogue and the latency store to the player routes.
func withRegions(d api.PlayerDeps, c *regions.Catalog, l *store.Latencies) api.PlayerDeps {
	d.Regions = c
	d.Latencies = l
	return d
}

// withRosters adds the signed-roster builder of peer-hosted matches to the player routes. It is
// separate from playerDeps so the tests that build playerDeps without Economy keep doing so.
func withRosters(d api.PlayerDeps, b *roster.Builder) api.PlayerDeps {
	d.Rosters = b
	return d
}

// indexPruneInterval is how often the queue index drops the members of entries that left
// the queue; indexPruneMargin is how recent a member must be to be left for the next pass
// (store.Queue.PruneIndex).
const (
	indexPruneInterval = 10 * time.Minute
	indexPruneMargin   = 5 * time.Minute
)

// pruneIndex runs store.Queue.PruneIndex every interval until ctx ends. A failed pass is
// logged and retried at the next tick: the index only proposes, so a stale member costs a
// few bytes, never a wrong match.
func pruneIndex(ctx context.Context, q *store.Queue, interval, margin time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := q.PruneIndex(ctx, margin)
			if err != nil {
				if ctx.Err() == nil {
					log.Warn("cannot prune the queue index", slog.Any("error", err))
				}
				continue
			}
			if n > 0 {
				log.Info("queue index pruned", slog.Int("removed", n))
			}
		}
	}
}
