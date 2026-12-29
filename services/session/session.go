// Command session is the Otomo session service: it owns the social state of a player
// outside a match — their profile, presence, friends, blocks and party — and delivers
// the events that change it to clients.
//
// One binary, two commands. serve runs the HTTP service; migrate applies the embedded
// goose migrations. Migrations are a separate one-shot step rather than startup work
// because several replicas starting at once would each try to migrate, and because a
// schema change should be a deliberate, observable act with its own exit code rather
// than a side effect of a restart.
//
// This service holds no signing key. It verifies player tokens against Auth's JWKS and
// staff tokens against PHP Admin Auth's, and mints neither, so a compromised Session
// container cannot issue a token for any domain.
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
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"
	"github.com/otomo-live/otomo/services/session/internal/allocator"
	"github.com/otomo-live/otomo/services/session/internal/api"
	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/authclient"
	"github.com/otomo-live/otomo/services/session/internal/config"
	"github.com/otomo-live/otomo/services/session/internal/economy"
	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/experiments"
	"github.com/otomo-live/otomo/services/session/internal/ext"
	"github.com/otomo-live/otomo/services/session/internal/launch"
	"github.com/otomo-live/otomo/services/session/internal/loadout"
	"github.com/otomo-live/otomo/services/session/internal/loadoutcache"
	"github.com/otomo-live/otomo/services/session/internal/presence"
	"github.com/otomo-live/otomo/services/session/internal/privacy"
	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/ratelimit"
	"github.com/otomo-live/otomo/services/session/internal/reaper"
	"github.com/otomo-live/otomo/services/session/internal/rules"
	"github.com/otomo-live/otomo/services/session/internal/server"
	"github.com/otomo-live/otomo/services/session/internal/servicekey"
	"github.com/otomo-live/otomo/services/session/internal/store"
	"github.com/otomo-live/otomo/services/session/migrations"
)

// version is the build identifier reported in the startup log line and as
// session_build_info on /metrics. The Docker build stamps it with
// -X main.version=${GIT_SHA}; a plain `go build` leaves the "dev" default.
var version = "dev"

const (
	// bootTimeout bounds the two start-up probes that can hang on a network problem —
	// the Postgres ping and the Valkey ping. Neither is given its own timeout: they are
	// both "is the dependency there", and a container that fails either should die with
	// one message rather than two.
	bootTimeout = 5 * time.Second

	usage = `usage: session [command]

commands:
  serve    run the HTTP service (default)
  migrate  apply the embedded database migrations
`
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run dispatches the first argument to a subcommand and returns its process exit code.
// No arguments means serve, which is the default. Anything unrecognised prints the usage
// text and returns 2.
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

// runServe runs the HTTP service until the process is signalled, then shuts all three
// listeners down within cfg.ShutdownTimeout.
//
// Startup is fail-fast for everything this process can check locally and patient about
// everything it cannot. Postgres and Valkey are checked before the readiness flag is set,
// so a misconfigured container dies immediately with a specific message rather than
// serving errors: Postgres holds the durable state, and Valkey holds the event stream
// without which no client would ever be told that anything changed.
//
// The two issuers are the exception. An unavailable JWKS is not a reason to refuse to
// start, because the endpoint may simply not be deployed yet — the service starts,
// rejects every token on that domain until keys arrive, and reports itself unready in the
// meantime. That keeps a Session deploy from being coupled to a deploy of Auth or of PHP
// Admin Auth.
func runServe(args []string) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	if code := parse(flags, args); code >= 0 {
		return code
	}

	// First, because it needs nothing: a route with no class is a build that must not
	// run, whatever the environment says (02-ops-gates R26).
	if err := server.CheckClasses(); err != nil {
		fmt.Fprintln(os.Stderr, "route classes:", err)
		return 1
	}

	cfg, err := config.Load(config.ModeServe)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := newLogger(cfg.LogLevel)
	log.Info("session starting",
		slog.String("version", version),
		slog.String("listen_addr", cfg.ListenAddr),
		slog.String("metrics_addr", cfg.MetricsAddr),
		slog.String("internal_addr", cfg.InternalAddr),
		slog.String("player_issuer", cfg.PlayerIssuer),
		slog.String("staff_issuer", cfg.StaffIssuer),
		slog.Duration("event_hold", cfg.EventHold),
		slog.String("patch_url", cfg.PatchURL),
		slog.String("rules_channel", cfg.RulesChannel),
		slog.Bool("require_release_header", cfg.RequireReleaseHeader),
		slog.Bool("ext_indexes", cfg.ExtIndexes),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bootCtx, cancelBoot := context.WithTimeout(ctx, bootTimeout)
	defer cancelBoot()

	db, err := store.NewPool(bootCtx, cfg)
	if err != nil {
		log.Error("postgres unusable at startup", slog.Any("error", err))
		return 1
	}
	defer db.Close()

	// The extension-index reconciler's connections: straight to Postgres when a pooler sits in
	// front of it (design/46 §2), the main pool otherwise.
	extPool := db.Pool
	if cfg.DatabaseDirectURL != "" && cfg.DatabaseDirectURL != cfg.DatabaseURL {
		direct, err := store.NewDirectPool(bootCtx, cfg.DatabaseDirectURL)
		if err != nil {
			log.Error("postgres (direct) unusable at startup", slog.Any("error", err))
			return 1
		}
		defer direct.Close()
		extPool = direct
	}

	evts, err := events.New(bootCtx, cfg.ValkeyURL)
	if err != nil {
		log.Error("valkey unusable at startup", slog.Any("error", err))
		return 1
	}
	defer evts.Close()

	// One pub/sub subscription for the whole instance, fanned out to the held polls
	// (SE-4). When ctx ends it closes the hub, so held polls answer at once and the
	// server's shutdown does not wait out a 25 s hold.
	hub := events.NewHub()
	go evts.Subscribe(ctx, hub, log)

	// SES-D5: expired invites cannot be accepted anyway; this only stops them piling up.
	go sweepInvites(ctx, db, log)

	// SE-3: presence shares the event stream's Valkey connection. Every instance trims
	// the online set every 15 s; the trim script hands each player who went offline to
	// exactly one instance.
	pres := presence.NewService(presence.New(evts.Conn()), db, evts, log)
	go pres.Run(ctx)

	// Party members offline for reaper.OfflineGrace leave their party, so a returning
	// player starts fresh and a party is not held by someone gone.
	go reaper.New(db, pres, evts, log).Run(ctx)

	// Start is deliberately before the verifiers gate readiness: it returns immediately
	// and fetches in the background, so the boot timeout above only ever covers the two
	// pings.
	// The player keys come from the file Auth exports; the URL is for local
	// development and loses to the file when both are set (01-auth §5.2).
	var playerVerifier *auth.Verifier
	switch {
	case cfg.PlayerJWKSFile != "":
		if cfg.PlayerJWKSURL != "" {
			log.Warn("player jwks: both a file and a URL are configured; using the file, the URL is ignored",
				slog.String("file", cfg.PlayerJWKSFile), slog.String("url", cfg.PlayerJWKSURL))
		} else {
			log.Info("player jwks: using the file", slog.String("file", cfg.PlayerJWKSFile))
		}
		playerVerifier = auth.NewPlayerFileVerifier(
			cfg.PlayerJWKSFile, cfg.PlayerIssuer, cfg.PlayerAudience, cfg.JWTClockSkew, log)
	default:
		log.Warn("player jwks: fetching over HTTP; this is for local development only, set SESSION_PLAYER_JWKS_FILE in a deployment",
			slog.String("url", cfg.PlayerJWKSURL))
		playerVerifier = auth.NewPlayerVerifier(
			cfg.PlayerJWKSURL, cfg.PlayerIssuer, cfg.PlayerAudience, cfg.JWKSRefresh, cfg.JWTClockSkew, log)
	}
	playerVerifier.Start(ctx)
	staffVerifier := auth.NewStaffVerifier(
		cfg.StaffJWKSURL, cfg.StaffIssuer, cfg.StaffAudience, cfg.JWKSRefresh, cfg.JWTClockSkew, log)
	staffVerifier.Start(ctx)

	cancelBoot()

	// LB-1: session.rules from the live server manifest on Patch's internal listener,
	// every SESSION_RULES_POLL. It serves the compiled-in defaults until its first good
	// document, and keeps the last good rules through any failure, so it never gates
	// readiness. Without a key it stays on the defaults.
	var (
		ruleSource   rules.Source       = rules.Static{R: rules.Defaults()}
		rankSource   rank.Source        = rank.Static{T: rank.Defaults()}
		extSource    ext.Source         = ext.Static{D: ext.Default()}
		expSource    experiments.Source = experiments.Static{}
		releaseHead  server.ReleaseHead
		loadoutRules api.LoadoutRules // nil without a Patch key: the loadout routes answer 503
	)
	collectors := pres.Collectors()
	if cfg.PatchKeyPath != "" {
		key, err := readKeyFile(cfg.PatchKeyPath)
		if err != nil {
			log.Error("patch service key unusable at startup", slog.Any("error", err))
			return 1
		}
		loader := rules.NewLoader(rules.LoaderConfig{
			PatchURL: cfg.PatchURL,
			Channel:  cfg.RulesChannel,
			Key:      key,
			Interval: cfg.RulesPoll,
			Log:      log,
		})
		go loader.Run(ctx)
		ruleSource, releaseHead = loader, loader
		// session.rank is followed the same way and on the same interval: the tier ladder is
		// policy, and publishing one must not need a deploy.
		rankLoader := rank.NewLoader(rank.LoaderConfig{
			PatchURL: cfg.PatchURL,
			Channel:  cfg.RulesChannel,
			Key:      key,
			Interval: cfg.RulesPoll,
			Log:      log,
		})
		go rankLoader.Run(ctx)
		rankSource = rankLoader
		// design/28: the player's extension fields, and the indexes the document declares.
		// Reconciliation hangs off the loader so it runs when the declaration changes rather
		// than on a timer of its own; with SESSION_EXT_INDEXES off it logs and creates
		// nothing, which is the default and what every deployment gets.
		// The reconciler runs on its own goroutine: of several copies only the one holding
		// its advisory lock changes the indexes, and the others try again every RulesPoll
		// until they have seen the document through (design/38-replica-audit.md).
		extReconciler := ext.NewReconciler(extPool, ext.PlayerProfile, cfg.ExtIndexes, log)
		go extReconciler.Run(ctx, cfg.RulesPoll)
		extLoader := ext.NewLoader(ext.LoaderConfig{
			PatchURL: cfg.PatchURL,
			Channel:  cfg.RulesChannel,
			Key:      key,
			Interval: cfg.RulesPoll,
			Log:      log,
			OnDocument: func(_ context.Context, d *ext.Document) {
				extReconciler.Want(d)
			},
		})
		go extLoader.Run(ctx)
		extSource = extLoader
		// design/37 §10: the experiments a player is served, from the same manifest.
		expLoader := experiments.NewLoader(experiments.LoaderConfig{
			PatchURL: cfg.PatchURL,
			Channel:  cfg.RulesChannel,
			Key:      key,
			Interval: cfg.RulesPoll,
			Log:      log,
		})
		go expLoader.Run(ctx)
		expSource = expLoader
		collectors = append(collectors, expLoader.Collectors()...)
		if !cfg.ExtIndexes {
			log.Info("SESSION_EXT_INDEXES is off; declared extension indexes are logged and not created")
		}
		// LO-5: loadouts are checked against the Config document Patch serves for the
		// same channel, read on demand when a player saves (see internal/loadout).
		loadoutRules = loadout.NewValidator(loadout.NewPatchSource(loadout.PatchConfig{
			PatchURL: cfg.PatchURL,
			Channel:  cfg.RulesChannel,
			Key:      key,
			Log:      log,
		}))
		collectors = append(collectors, loader.Collectors()...)
		collectors = append(collectors, rankLoader.Collectors()...)
		collectors = append(collectors, extLoader.Collectors()...)
	} else {
		log.Warn("SESSION_PATCH_KEY_PATH is not set; session.rules, session.rank and ext.session.player stay at their compiled-in defaults, so no extension field is declared and none can be written")
	}

	// LB-3: launches ask the Allocator for a game server after launching is committed,
	// and the sweep repeats any launch a restart cut short. Without a key, launching
	// answers 503 launch_unavailable.
	var (
		launcher api.Launcher
		tickets  api.TicketIssuer
		status   launch.StatusReader
	)
	if cfg.AllocatorKeyPath != "" {
		key, err := readKeyFile(cfg.AllocatorKeyPath)
		if err != nil {
			log.Error("allocator service key unusable at startup", slog.Any("error", err))
			return 1
		}
		alloc := allocator.New(cfg.AllocatorURL, key, nil)
		l := launch.New(ctx, db, alloc, evts, log)
		go l.Run(ctx)
		launcher, tickets, status = l, alloc, alloc
		collectors = append(collectors, l.Collectors()...)
	} else {
		log.Warn("SESSION_ALLOCATOR_KEY_PATH is not set; lobby launches answer 503 launch_unavailable")
	}

	// A player's display slots: setting one asks economy for the item — its catalogue entry, the
	// slot it can fill, and whether the player holds it — with the D4 key Session presents there.
	// Without a key, every set answers 503 display_unavailable and the reads keep working: a
	// pointer already stored does not need the catalogue to be returned.
	var displayItems api.DisplayItems
	var expEconomy experiments.EconomyCounter
	var expLogins experiments.LoginCounter
	if cfg.EconomyKeyPath != "" {
		key, err := readKeyFile(cfg.EconomyKeyPath)
		if err != nil {
			log.Error("economy service key unusable at startup", slog.Any("error", err))
			return 1
		}
		econ := economy.New(cfg.EconomyURL, key, nil)
		displayItems = econ
		expEconomy = econ
	} else {
		log.Warn("SESSION_ECONOMY_KEY_PATH is not set; setting a display slot answers 503 display_unavailable")
	}

	// The staff player detail's linked accounts come from Auth's internal API with
	// auth_session.key (design/21 §9). Without the URL or the key the field is null, which
	// the page shows as unavailable; nothing else about the detail changes.
	var linkedAccounts api.LinkedAccountsReader
	if cfg.AuthURL != "" && cfg.AuthKeyPath != "" {
		key, err := readKeyFile(cfg.AuthKeyPath)
		if err != nil {
			log.Error("auth service key unusable at startup", slog.Any("error", err))
			return 1
		}
		linkedAccounts = authclient.New(cfg.AuthURL, key, cfg.AuthTimeout, nil)
		// The metrics job asks about hundreds of players at once, so its calls get longer.
		expLogins = authclient.New(cfg.AuthURL, key, 30*time.Second, nil)
	} else {
		log.Info("SESSION_AUTH_URL or SESSION_AUTH_KEY_PATH is not set; the staff player detail shows linked accounts as unavailable")
	}

	// design/37 §11.2: the experiment metrics job. Of several copies the one holding the
	// lock computes a run; the rest skip it.
	if cfg.ExperimentMetricsEvery > 0 {
		job := &experiments.Job{Store: db, Defs: expSource, Logins: expLogins, Economy: expEconomy, Log: log}
		go job.Run(ctx, cfg.ExperimentMetricsEvery, db.TryExperimentJob)
	}

	// LB-4: a match's end returns its party to forming, told by the Allocator's
	// callback on the internal listener or found by the repair poll. The poll needs the
	// Allocator key; the callback needs session_allocator.key, and without it every call
	// to the internal listener answers 401.
	returner := launch.NewReturner(ctx, db, status, evts, log)
	if status != nil {
		go returner.Run(ctx)
	}
	collectors = append(collectors, returner.Collectors()...)
	internalKeyPaths := map[servicekey.Role]string{}
	if cfg.CallbackKeyPath != "" {
		internalKeyPaths[servicekey.RoleAllocator] = cfg.CallbackKeyPath
	} else {
		log.Warn("SESSION_CALLBACK_KEY_PATH is not set; the Allocator's callback answers 401 and only the repair poll returns parties from a match")
	}
	// The Matchmaker's internal routes (03-matchmaker §7.3).
	if cfg.MatchmakerKeyPath != "" {
		internalKeyPaths[servicekey.RoleMatchmaker] = cfg.MatchmakerKeyPath
	}
	// Chat reads a party's roster to decide a party channel's audience. Without this key the
	// read is 401 to chat, which chat turns into membership_unavailable: every party channel
	// refuses its own members, and the only trace is a line on chat's log.
	if cfg.ChatKeyPath != "" {
		internalKeyPaths[servicekey.RoleChat] = cfg.ChatKeyPath
	} else {
		log.Warn("SESSION_CHAT_KEY_PATH is not set; chat cannot read a party's roster and every party channel will answer membership_unavailable")
	}
	// The economy asks whether a player exists before it records a reward for them. Without this
	// key that read is 401 to economy, which then refuses every mint (503) rather than record one
	// for an id it cannot verify.
	if cfg.EconomyCallerKeyPath != "" {
		internalKeyPaths[servicekey.RoleEconomy] = cfg.EconomyCallerKeyPath
	} else {
		log.Warn("SESSION_ECONOMY_CALLER_KEY_PATH is not set; the economy cannot verify a player and will refuse to record entitlements")
	}
	var callbackKeys *servicekey.Keys
	if len(internalKeyPaths) > 0 {
		callbackKeys, err = servicekey.LoadKeys(internalKeyPaths)
		if err != nil {
			log.Error("internal listener keys unusable at startup", slog.Any("error", err))
			return 1
		}
	}

	// Export and erasure (design/41): every service that holds player data answers for itself
	// on its subject routes; this worker calls them in order and records what each did. A
	// service with no URL or key is skipped and the request's audit says so. Every copy runs
	// the worker; a request is claimed under a lease, so one copy works it.
	subjects, err := privacySubjects(cfg, log)
	if err != nil {
		log.Error("data request subjects unusable at startup", slog.Any("error", err))
		return 1
	}
	subjects["session"] = privacy.Local{
		Store: db, Streams: evts, Presence: presence.New(evts.Conn()),
		Publish: func(ctx context.Context, notices []store.Notice) {
			for _, n := range notices {
				if _, err := evts.Publish(ctx, n.PlayerID, n.Type, n.Payload); err != nil {
					log.Warn("event not published after an erasure", slog.String("type", n.Type), slog.Any("error", err))
				}
			}
		},
	}
	worker := privacy.NewWorker(db, subjects, privacy.Settings{
		Interval: cfg.PrivacyInterval, Lease: cfg.PrivacyLease, Backoff: cfg.PrivacyBackoff,
		FailAfter: int(cfg.PrivacyFailAfter), BundleTTL: cfg.DataBundleTTL,
	}, log)
	go worker.Run(ctx)
	collectors = append(collectors, worker.Collectors()...)
	go sweepRetention(ctx, db, store.Retention{
		RankAwards: cfg.RetentionRankAwards, ExtWrites: cfg.RetentionExtWrites, AuditLog: cfg.RetentionAuditLog,
		DataRequests: cfg.RetentionDataRequests, FailedExportTTL: cfg.DataBundleTTL,
		Exposures: cfg.RetentionExposures,
	}, cfg.RetentionSweep, log)

	// The ops gates: hold ops's snapshot. Until the first answer the gate is
	// unarmed, and a failed fetch keeps what is held.
	gateMetrics := server.NewGateMetrics()
	collectors = append(collectors, gateMetrics.Collectors()...)
	gate, err := enforcer.New(cfg.Gate, enforcer.Deps{Metrics: gateMetrics, Logger: log, RequestID: api.RequestID})
	if err != nil {
		log.Error("gate unusable at startup", slog.Any("error", err))
		return 1
	}
	go gate.Run(ctx)

	srv := server.New(cfg, server.Deps{
		PlayerVerifier: playerVerifier,
		StaffVerifier:  staffVerifier,
		Collectors:     collectors,
		CallbackKeys:   callbackKeys,
		Release:        releaseHead,
		Gate:           gate,
		Handlers: &api.Handlers{
			Profiles:       db,
			Log:            log,
			Rules:          ruleSource,
			Events:         evts,
			History:        evts,
			Hub:            hub,
			EventHold:      cfg.EventHold,
			Parties:        db,
			Publisher:      evts,
			Launcher:       launcher,
			Tickets:        tickets,
			Returns:        returner,
			Presence:       pres,
			Match:          db,
			Friends:        db,
			FriendIDs:      db,
			Invites:        db,
			Follows:        db,
			Admin:          db,
			LinkedAccounts: linkedAccounts,
			Limits:         ratelimit.New(evts.Conn()),

			// LO-2/LO-3: Postgres is the truth and Valkey the write-through cache.
			Loadouts:     loadoutcache.NewRepo(db, loadoutcache.New(evts.Conn()), log),
			LoadoutRules: loadoutRules,

			// Battle points: the rows are Postgres, the ladder is session.rank.
			Ranks:     db,
			RankRules: rankSource,

			// Display slots: the rows are Postgres, the slot names are session.rules, and the
			// item's facts — including whether the player owns it — are economy's.
			Display:      db,
			DisplayItems: displayItems,

			// Instance-declared extension fields: the rows are Postgres, the shape is
			// ext.session.player.
			Exts:     db,
			ExtRules: extSource,

			// Age and consent, and the export and erasure requests (design/41).
			Ages:             db,
			AgeTrustClient:   cfg.AgeTrustClient,
			DataRequests:     db,
			DataRequestSteps: privacy.Steps,
			EraseCooldown:    cfg.DataEraseCooldown,
			ExportInterval:   cfg.DataExportInterval,
			ExportCooldown:   cfg.DataExportCooldown,
			// Experiments: the definitions are the release's, the exposures and the computed
			// days are Postgres.
			Experiments:       expSource,
			ExperimentData:    db,
			ExperimentChannel: cfg.RulesChannel,
		},
		Ready:   readyCheck(db, evts, playerVerifier, staffVerifier),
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

// readyCheck composes the four things /readyz must be honest about: Postgres reachable,
// Valkey reachable, and at least one key fetched from each of the two identity domains.
//
// All four are cheap by construction — the database probe is rate-limited inside
// store.DB, the Valkey probe is one PING on a multiplexed connection, and the key checks
// read in-memory maps — because a load balancer may call this every second. They are
// joined rather than short-circuited so the response names every reason at once; an
// operator fixing one problem should not have to discover the next by waiting for another
// poll.
//
// Both domains are required, and neither is optional on the grounds that "only some
// routes need it": a Session that cannot verify players cannot serve the game at all, and
// one that cannot verify staff cannot be administered. Reporting ready while either is
// dark would let a load balancer send traffic this instance can only answer with 401s.
func readyCheck(db *store.DB, evts *events.Client, player, staff *auth.Verifier) func(context.Context) error {
	return func(ctx context.Context) error {
		var errs []error
		if err := db.Ready(ctx); err != nil {
			errs = append(errs, err)
		}
		if err := evts.Ping(ctx); err != nil {
			errs = append(errs, err)
		}
		if !player.Ready(ctx) {
			if f := player.File(); f != "" {
				errs = append(errs, fmt.Errorf("player jwks file %s has not loaded", f))
			} else {
				errs = append(errs, fmt.Errorf("player jwks not fetched yet from %s", player.URL()))
			}
		}
		if !staff.Ready(ctx) {
			errs = append(errs, fmt.Errorf("staff jwks not fetched yet from %s", staff.URL()))
		}
		return errors.Join(errs...)
	}
}

// readKeyFile reads a D4 service key file and returns its text, ready to send as a
// bearer token. The key itself never appears in an error.
func readKeyFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read key file %q: %w", path, err)
	}
	key := strings.TrimSpace(string(raw))
	if len(key) < 43 { // 32 bytes of base64url
		return "", fmt.Errorf("key file %q is too short to be a generated service key", path)
	}
	return key, nil
}

// privacySubjects builds the HTTP subjects from the configuration: Auth, the economy and
// Patch with the URLs and keys Session already holds for them, and chat, the Matchmaker and
// telemetry with their own. An unset URL or key path leaves that service out. A key file
// that does not exist is a warning, not a failed start, so a host upgraded before
// generate-secrets.sh made the new keys still starts; every request then records that
// service as not asked. A key file that exists and is unusable is a start-up error, like
// every other key here.
func privacySubjects(cfg config.Config, log *slog.Logger) (map[string]privacy.Subject, error) {
	out := map[string]privacy.Subject{}
	for _, s := range []struct{ name, url, keyPath string }{
		{"auth", cfg.AuthURL, cfg.AuthKeyPath},
		{"economy", cfg.EconomyURL, cfg.EconomyKeyPath},
		{"patch", cfg.PatchURL, cfg.PatchKeyPath},
		{"allocator", cfg.AllocatorURL, cfg.AllocatorKeyPath},
		{"chat", cfg.PrivacyChatURL, cfg.PrivacyChatKeyPath},
		{"matchmaker", cfg.PrivacyMatchmakerURL, cfg.PrivacyMatchmakerKeyPath},
		{"telemetry", cfg.PrivacyTelemetryURL, cfg.PrivacyTelemetryKeyPath},
	} {
		if s.url == "" || s.keyPath == "" {
			continue
		}
		if _, err := os.Stat(s.keyPath); errors.Is(err, os.ErrNotExist) {
			log.Warn("data requests will not ask this service: its key file does not exist (run deploy/scripts/generate-secrets.sh)",
				slog.String("service", s.name), slog.String("key_file", s.keyPath))
			continue
		}
		key, err := readKeyFile(s.keyPath)
		if err != nil {
			return nil, fmt.Errorf("%s subject: %w", s.name, err)
		}
		out[s.name] = privacy.NewHTTPSubject(s.name, s.url, key, cfg.PrivacyTimeout, nil)
	}
	return out, nil
}

// sweepRetention runs the retention sweep (design/41 §6) every interval until ctx ends. Every
// copy runs it; the advisory lock inside lets one of them sweep at a time.
func sweepRetention(ctx context.Context, db *store.DB, r store.Retention, every time.Duration, log *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			removed, ran, err := db.SweepRetention(ctx, r, time.Now())
			switch {
			case err != nil && ctx.Err() == nil:
				log.Warn("retention sweep failed", slog.Any("error", err))
			case ran:
				for table, n := range removed {
					if n > 0 {
						log.Info("retention sweep", slog.String("table", table), slog.Int64("rows", n))
					}
				}
			}
		}
	}
}

// inviteSweepInterval is how often expired party invites are deleted (SES-D5).
const inviteSweepInterval = time.Minute

// sweepInvites deletes expired party invites every inviteSweepInterval until ctx ends.
// Every instance runs it; the DELETE is idempotent, so running it twice costs one
// statement.
func sweepInvites(ctx context.Context, db *store.DB, log *slog.Logger) {
	t := time.NewTicker(inviteSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := db.DeleteExpiredInvites(ctx); err != nil && ctx.Err() == nil {
				log.Warn("expired invite sweep failed", slog.Any("error", err))
			}
		}
	}
}

// runMigrate applies the embedded goose migrations and returns.
//
// It opens its own database/sql handle rather than the pgx pool, because goose wants a
// *sql.DB and this runs as a one-shot command, never alongside serve. Applying the same
// migrations twice is a no-op: goose tracks applied versions in its own table, so the
// Jenkins migration job can run before every deploy without needing to know whether it
// already did (SES-A2).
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

// parse parses a subcommand's flags. It returns -1 when the caller should carry on, or an
// exit code to return immediately: 0 for an explicit -h/-help, 2 for a malformed flag or
// a stray non-flag argument.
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

// newLogger returns the process-wide JSON logger: one JSON object per line on stdout at
// the configured level. Logs go to stdout rather than stderr so the container log stream
// is a single ordered sequence.
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}
