// Command patch is the Otomo patch service: it serves the current release manifest per
// channel and the content-addressed blobs those manifests name.
//
// Patch is deliberately small and read-only. It holds no authoring logic — Config owns
// that — and it connects to Postgres as the read-only role patch_ro, so a compromised
// Patch container cannot change a release. This ticket is only the skeleton: the
// manifest loader (PAT-B2), the NOTIFY listener (PAT-B3/B4), the manifest endpoint
// (PAT-B5) and blob delivery (PAT-A2) arrive later. There is one command, serve, and no
// migrate command, because Patch owns no schema.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/patch/internal/api"
	"github.com/otomo-live/otomo/services/patch/internal/auth"
	"github.com/otomo-live/otomo/services/patch/internal/blob"
	"github.com/otomo-live/otomo/services/patch/internal/cdn"
	"github.com/otomo-live/otomo/services/patch/internal/config"
	"github.com/otomo-live/otomo/services/patch/internal/curated"
	"github.com/otomo-live/otomo/services/patch/internal/curation"
	"github.com/otomo-live/otomo/services/patch/internal/hostcheck"
	"github.com/otomo-live/otomo/services/patch/internal/manifest"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/server"
	"github.com/otomo-live/otomo/services/patch/internal/servicekey"
	"github.com/otomo-live/otomo/services/patch/internal/store"
	"github.com/otomo-live/otomo/services/patch/migrations"
)

// version is the build identifier reported in the startup log line and as
// patch_build_info on /metrics. The Docker build stamps it with
// -X main.version=${GIT_SHA}; a plain `go build` leaves the "dev" default.
var version = "dev"

const (
	dbPingTimeout       = 5 * time.Second
	manifestLoadTimeout = 10 * time.Second

	usage = `usage: patch [command]

commands:
  serve    run the HTTP service (default)
  migrate  apply the recording-index migrations to PATCH_RECORDINGS_DATABASE_URL
`
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run dispatches the first argument to the serve command and returns its process exit
// code. No arguments means serve, which is the default. Anything unrecognised prints
// the usage text and returns 2.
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

// runServe runs the HTTP service until the process is signalled, then shuts both
// listeners down within cfg.ShutdownTimeout.
//
// Startup is fail-fast for everything this process can check locally and patient about
// everything it cannot. Postgres and the blob root are checked before the readiness
// flag is set, so a misconfigured container dies immediately with a specific message
// rather than serving errors. PHP Admin Auth is the exception, exactly as it is for
// Config: an unavailable JWKS is not a reason to refuse to start, because the endpoint
// may not be deployed yet — Patch starts, rejects every restricted-channel token until
// keys arrive, and reports itself unready in the meantime. Manifests are the other
// exception: a Config database with no channel heads yet, or a transient read failure,
// must not crash-loop Patch. The initial LoadAll is attempted with a timeout, its
// failure is logged, and /readyz stays 503 until a later retry succeeds (PAT-B4).
func runServe(args []string) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	if code := parse(flags, args); code >= 0 {
		return code
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := newLogger(cfg.LogLevel)
	log.Info("patch starting",
		slog.String("version", version),
		slog.String("listen_addr", cfg.ListenAddr),
		slog.String("metrics_addr", cfg.MetricsAddr),
		slog.String("internal_addr", cfg.InternalAddr),
		slog.String("blob_root", cfg.BlobRoot),
		slog.String("staff_issuer", cfg.StaffIssuer),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bootCtx, cancelBoot := context.WithTimeout(ctx, dbPingTimeout)
	defer cancelBoot()

	db, err := store.NewPool(bootCtx, cfg)
	if err != nil {
		log.Error("postgres unusable at startup", slog.Any("error", err))
		return 1
	}
	defer db.Close()

	// Patch never writes to the volume, and the image mounts it read-only. The check
	// here is only that it exists and is a directory: a missing volume would make
	// every blob request a 404, which is worth failing at start-up over.
	blobs, err := blob.NewRoot(cfg.BlobRoot)
	if err != nil {
		log.Error("blob root unusable at startup", slog.Any("error", err))
		return 1
	}

	// Recorded content is a second, opt-in store: its own database, its own writable
	// volume, its own identity domain. Everything below is skipped when
	// PATCH_RECORDINGS_DATABASE_URL and PATCH_RECORDING_ROOT are unset, and a deployment
	// that never turns recordings on serves releases exactly as before, with the
	// recording routes absent rather than broken.
	var (
		copyID         = recording.NewCopyID() // this process, in the tables several copies share
		recDB          *store.DB
		recordings     api.Recordings
		recordingBlobs *recording.Blobs
		playerVerifier *auth.Verifier
		recRepo        *recording.Repo
		hostCheck      hostcheck.Checker
	)
	if cfg.RecordingsDatabaseURL != "" {
		recCtx, cancelRecCtx := context.WithTimeout(ctx, dbPingTimeout)
		recDB, err = store.NewRecordingsPool(recCtx, cfg)
		cancelRecCtx()
		if err != nil {
			log.Error("recordings database unusable at startup", slog.Any("error", err))
			return 1
		}
		defer recDB.Close()

		recordingBlobs, err = recording.NewBlobs(cfg.RecordingRoot)
		if err != nil {
			log.Error("recording root unusable at startup", slog.Any("error", err))
			return 1
		}
		// An upload killed by SIGKILL leaves its temp file behind; nothing else will ever
		// look at it. Sweeping once at start-up is enough because the only thing that
		// leaks is a file no process is writing any more. Copies share the volume, so this
		// also sees the other copies' uploads in flight; it removes only files untouched for
		// an hour, and a file being written is touched by every write.
		if n, err := recordingBlobs.SweepTemps(); err != nil {
			log.Warn("could not sweep recording temp files", slog.Any("error", err))
		} else if n > 0 {
			log.Info("swept stale recording temp files", slog.Int("files", n))
		}
		recRepo = recording.NewRepo(recDB.Pool)
		recordings = recRepo
		if cfg.PlayerUploadEnabled() {
			if missing := missingFiles(cfg.AllocatorKeyFile, cfg.MatchmakerKeyFile); len(missing) > 0 {
				// A host whose secrets predate these keys still starts: the upload route is simply
				// not registered, and generate-secrets.sh plus a restart switches it on.
				log.Warn("player replay uploads are off: the host-check key files were not found; run deploy/scripts/generate-secrets.sh and restart",
					slog.Any("missing", missing))
			} else {
				// A file that exists but is malformed, or a bad URL, is a start-up failure: a
				// player upload that cannot verify its host must not be reachable at all.
				hostCheck, err = hostcheck.NewClient(cfg.AllocatorURL, cfg.AllocatorKeyFile, cfg.MatchmakerURL, cfg.MatchmakerKeyFile)
				if err != nil {
					log.Error("player upload host check unusable at startup", slog.Any("error", err))
					return 1
				}
			}
		}
	}

	// Curated lists are published in Config, so this loader reads the release database that
	// is already open (the read-only patch_ro role) rather than the recordings database: the
	// order is release data, and the order Patch serves is the one the live release pinned.
	// It runs only alongside recordings, because a list is a list of recordings.
	//
	// Its first pass is its initial load — Run refreshes before it waits — and a failure
	// there is not fatal: a deployment whose release predates the namespace serves no lists,
	// and one with a transient read failure serves the previous publication.
	var (
		curatedLists api.CuratedLists
		curationAPI  api.Curation
	)
	if recordings != nil {
		holder := curated.NewHolder()
		curatedLoader := &curated.Loader{DB: db.Pool, Holder: holder, Log: log}
		go curatedLoader.Run(ctx, cfg.PollInterval)

		// Rule-driven lists (`patch.curation`) share the manual lists' serving path: one
		// ?list= route, one name space, one owner per name. The rules are read from the same
		// live release; the snapshots they produce live in the recordings database, which is
		// why this needs recDB and not only the read-only pool. With no rule enabled the
		// worker finds nothing to do and the service behaves as it did before.
		rules := curation.NewHolder()
		svc := &curation.Service{Rules: rules, Store: curation.NewStore(recDB.Pool), Manual: holder, Log: log, WorkerID: copyID}
		ruleLoader := &curation.Loader{DB: db.Pool, Holder: rules, Log: log, OnPublish: svc.Nudge}
		go ruleLoader.Run(ctx, cfg.PollInterval)
		go svc.Run(ctx)

		curatedLists, curationAPI = svc, svc
	}

	// Start is deliberately before the verifier gates readiness: it returns
	// immediately and fetches in the background, so the boot timeout above only ever
	// covers Postgres. The verifier guards no route yet; PAT-B6 wires it to the dev
	// and staging manifest routes.
	verifier := auth.NewVerifier(cfg.StaffJWKSURL, cfg.StaffIssuer, cfg.StaffAudience, cfg.JWKSRefresh, cfg.JWTClockSkew)
	verifier.Start(ctx)

	// The player identity domain, for the two player-facing recording routes. A second
	// verifier rather than a second audience on the first: the two domains are separate
	// keys and separate issuers by design, and one verifier that accepted both would make
	// a staff token a valid player token.
	if cfg.PlayerJWKSFile != "" {
		playerVerifier = auth.NewFileVerifier(cfg.PlayerJWKSFile, cfg.PlayerIssuer, cfg.PlayerAudience, cfg.JWKSRefresh, cfg.JWTClockSkew, log)
		playerVerifier.Start(ctx)
	}

	cancelBoot()

	// The D4 keys the internal listener accepts (CF-3, R42, 03-matchmaker §8.1). A path that is set but
	// unusable is a start-up error; no path leaves that role's routes at 401, so a host
	// that has not generated a key yet still serves players.
	keyPaths := map[servicekey.Role]string{}
	if cfg.SessionKeyPath != "" {
		keyPaths[servicekey.RoleSession] = cfg.SessionKeyPath
	} else {
		log.Warn("PATCH_SESSION_KEY_PATH is not set; the internal server manifest routes refuse every caller")
	}
	if cfg.OpsKeyPath != "" {
		keyPaths[servicekey.RoleOps] = cfg.OpsKeyPath
	} else {
		log.Warn("PATCH_OPS_KEY_PATH is not set; the internal client policy route refuses every caller")
	}
	if cfg.MatchmakerKeyPath != "" {
		keyPaths[servicekey.RoleMatchmaker] = cfg.MatchmakerKeyPath
	} else {
		log.Warn("PATCH_MATCHMAKER_KEY_PATH is not set; the server manifest routes refuse the Matchmaker")
	}
	if cfg.ChatKeyPath != "" {
		keyPaths[servicekey.RoleChat] = cfg.ChatKeyPath
	} else {
		log.Warn("PATCH_CHAT_KEY_PATH is not set; the server manifest routes refuse chat")
	}
	if cfg.GameServerKeyPath != "" {
		keyPaths[servicekey.RoleGameServer] = cfg.GameServerKeyPath
	} else if recordings != nil {
		log.Warn("PATCH_GAMESERVER_KEY_PATH is not set; the recording upload and delete routes refuse every caller")
	}
	if cfg.AuthKeyPath != "" {
		keyPaths[servicekey.RoleAuth] = cfg.AuthKeyPath
	} else if recordings != nil {
		log.Warn("PATCH_AUTH_KEY_PATH is not set; the account-erasure hook refuses every caller")
	}
	var serviceKeys *servicekey.Keys
	if len(keyPaths) > 0 {
		serviceKeys, err = servicekey.LoadKeys(keyPaths)
		if err != nil {
			log.Error("service keys unusable at startup", slog.Any("error", err))
			return 1
		}
	}

	holder := &manifest.Holder{}
	loader := &manifest.Loader{DB: db.Pool, Log: log, Holder: holder}
	watcher := &manifest.Watcher{
		Loader:       loader,
		Pool:         db.Pool,
		Log:          log,
		PollInterval: cfg.PollInterval,
		ListenURL:    cfg.DatabaseDirectURL,
	}

	var (
		playerStore  api.PlayerStore
		moderation   api.Moderation
		subjects     api.SubjectStore
		playerUpload api.PlayerUploadConfig
	)
	if recRepo != nil {
		playerStore, moderation, subjects = recRepo, recRepo, recRepo
		if hostCheck != nil {
			playerUpload = api.PlayerUploadConfig{
				MaxBytes:         cfg.PlayerRecordingMaxBytes,
				Kinds:            cfg.PlayerRecordingKinds,
				DailyUploads:     int(cfg.PlayerDailyUploads),
				DailyBytes:       cfg.PlayerDailyBytes,
				MinInterval:      cfg.PlayerUploadMinInterval,
				Concurrency:      int(cfg.PlayerUploadConcurrency),
				Timeout:          cfg.PlayerUploadTimeout,
				Window:           cfg.PlayerUploadWindow,
				DiskCap:          cfg.RecordingDiskCap,
				ReportsPerDay:    int(cfg.PlayerReportsPerDay),
				MinRate:          cfg.PlayerUploadMinRate,
				FieldTimeout:     cfg.PlayerUploadFieldTime,
				MaxMatchDuration: cfg.PlayerMaxMatchDuration,
			}
		} else {
			// Reports are on whenever recordings are; only the upload needs the host check.
			playerUpload = api.PlayerUploadConfig{ReportsPerDay: int(cfg.PlayerReportsPerDay)}
		}
	}

	// The CDN is opt-in by PATCH_CDN_ENDPOINT. Unset, nothing below exists and Patch is the
	// content service exactly as before. A CDN that cannot be set up (an unreadable key file)
	// is logged as an error and left off: it must never take the content service down with it.
	var cdnSyncer *cdn.Syncer
	if cfg.CDNEnabled() {
		cdnSyncer = buildCDN(cfg, blobs, holder, log)
	}

	deps := server.Deps{
		Ready: recordingsReady(readyCheck(db, blobs, verifier), recDB, recordingBlobs, playerVerifier),
		Manifests: func() error {
			return errors.Join(holder.Ready(), watcher.Ready())
		},
		ManifestHolder:    holder,
		ServiceKeys:       serviceKeys,
		Verifier:          verifier,
		BlobRoot:          blobs,
		Recordings:        recordings,
		RecordingBlobs:    recordingBlobs,
		PlayerVerifier:    playerVerifier,
		RecordingMaxBytes: cfg.RecordingMaxBytes,
		Curated:           curatedLists,
		Curation:          curationAPI,
		Players:           playerStore,
		HostCheck:         hostCheck,
		PlayerUpload:      playerUpload,
		Moderation:        moderation,
		Subjects:          subjects,
		Version:           version,
		Logger:            log,
	}
	if cdnSyncer != nil {
		deps.CDN = cdnSyncer // only when enabled: a typed nil here would be a non-nil interface
	}
	srv := server.New(cfg, deps)
	if cdnSyncer != nil {
		cdnSyncer.Obs = srv.CDNObserver()
		// One copy uploads at a time; the others only look for what it uploaded. The lock is
		// on the release database, the one pool every copy has whether or not recordings are on.
		cdnSyncer.Exclusive = db.Exclusive(store.CDNLockKey)
		go cdnSyncer.Run(ctx)
	}
	// The retention sweep and the storage gauges. It runs on every replica; the delete skips rows
	// another one holds. What a curated list names is spared. The walk of the recording volume
	// runs on one copy at a time, about once per period for all of them, and so does the
	// prune of the recording tables' history rows (design/41 §6).
	if recRepo != nil {
		history := recording.HistoryRetention{
			ResolvedReports: cfg.RetentionResolvedReports,
			UploadQuota:     cfg.RetentionUploadQuota,
			ModerationLog:   cfg.RetentionModerationLog,
		}
		sweeper := &recording.Sweeper{
			Store: recRepo, Blobs: recordingBlobs,
			Retention: cfg.RecordingRetention, ServerRetention: cfg.RecordingRetentionServer,
			Interval: cfg.RecordingSweepInterval, Obs: srv.SweepObserver(), Log: log,
			Exclusive: recDB.Exclusive(store.OrphanLockKey),
			Prune: func(ctx context.Context, now time.Time) (map[string]int64, error) {
				out, _, err := recRepo.PruneHistoryExclusive(ctx, history, now, recording.DefaultSweepBatch)
				return out, err
			},
		}
		// Fail closed: the sweep deletes nothing until it knows what the curated lists and rules
		// protect. Without a source for that (or while the release database is unreachable) it
		// stays off and says so.
		if sp, ok := curatedLists.(interface {
			ProtectedIDs() []string
			ProtectionReady() bool
		}); ok {
			sweeper.Protected, sweeper.Ready = sp.ProtectedIDs, sp.ProtectionReady
		} else {
			sweeper.Ready = func() bool { return false }
		}
		go sweeper.Run(ctx)

		// Every copy must mount the same recording volume; this says so loudly in the log when
		// one does not (see recording.VolumeCheck).
		go (&recording.VolumeCheck{Store: recRepo, Blobs: recordingBlobs, ID: copyID, Log: log}).Run(ctx)
	}
	loader.OnPublish = func(e manifest.Entry) {
		srv.SetCurrentRelease(e.Channel, e.ReleaseID)
	}
	watcher.OnReload = srv.RecordManifestReload
	srv.SetReady(true)

	// A first load is attempted here, but a failure is not fatal: Config may not have
	// published anything yet, and PAT-B4's poll retries until it does.
	loadCtx, cancelLoad := context.WithTimeout(ctx, manifestLoadTimeout)
	if err := loader.LoadAll(loadCtx); err != nil {
		log.Error("initial manifest load failed; /readyz stays 503 until a retry succeeds",
			slog.Any("error", err))
	}
	cancelLoad()

	// The watcher keeps manifests fresh from here on: NOTIFY gives sub-second
	// propagation, the poll is the safety net for a missed notification, and a
	// reconnect reloads everything. It runs on the main context so a SIGTERM stops it.
	go watcher.Run(ctx)

	if err := srv.Run(ctx); err != nil {
		log.Error("listener stopped with an error", slog.Any("error", err))
		return 1
	}
	log.Info("shutdown complete")
	return 0
}

// readyCheck composes the three start-up dependencies /readyz must be honest about:
// Postgres reachable, the blob root still a directory, and at least one staff key
// fetched. The manifest check is supplied separately as holder.Ready, because it reads
// in-memory state rather than probing an external service.
//
// All three are cached or cheap by construction — the database probe is rate-limited
// inside store.DB, the blob check is a single stat, and the key check reads an
// in-memory map — because a load balancer may call this every second. The three are
// joined rather than short-circuited so the response names every reason at once; an
// operator fixing one problem should not have to discover the next by waiting for
// another poll.
func readyCheck(db *store.DB, blobs *blob.Root, verifier *auth.Verifier) func(context.Context) error {
	return func(ctx context.Context) error {
		var errs []error
		if err := db.Ready(ctx); err != nil {
			errs = append(errs, err)
		}
		if err := blobs.Ready(); err != nil {
			errs = append(errs, err)
		}
		// Not ready until PHP Admin Auth's JWKS has been fetched once. Until then this
		// service cannot verify a single restricted-channel token, so reporting ready
		// would let a load balancer send it traffic it can only answer with 401s.
		if !verifier.Ready(ctx) {
			errs = append(errs, fmt.Errorf("staff jwks not fetched yet from %s", verifier.Source()))
		}
		return errors.Join(errs...)
	}
}

// recordingsReady joins the recording store's readiness checks onto the release ones, and
// returns base unchanged when recordings are not configured.
//
// Each part is checked for the reason its release-side twin is: a recordings database that
// is down means no upload can be indexed and no list can be answered, an unusable recording
// root means a client would get a 404 for a recording the index says exists, and a player
// JWKS that has never answered means every "my recordings" request is a 401. Reporting
// ready in any of those states would send traffic to a service that cannot serve it.
func recordingsReady(base func(context.Context) error, db *store.DB, blobs *recording.Blobs, player *auth.Verifier) func(context.Context) error {
	if db == nil || blobs == nil || player == nil {
		return base
	}
	return func(ctx context.Context) error {
		errs := []error{base(ctx), db.Ready(ctx), blobs.Ready()}
		if !player.Ready(ctx) {
			errs = append(errs, fmt.Errorf("player jwks not fetched yet from %s", player.Source()))
		}
		return errors.Join(errs...)
	}
}

// runMigrate applies Patch's own schema — the recording index — and returns.
//
// This is the only command that writes a schema; the release path still reads Config's
// database and never migrates it. It reads PATCH_RECORDINGS_DATABASE_URL and the log level
// and nothing else (config.LoadRecordingsDatabase), so it runs on a fresh host before the
// recording volume exists, before Admin Auth's JWKS answers and before any service key has
// been generated.
func runMigrate(args []string) int {
	flags := flag.NewFlagSet("migrate", flag.ContinueOnError)
	if code := parse(flags, args); code >= 0 {
		return code
	}

	cfg, err := config.LoadRecordingsDatabase()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := newLogger(cfg.LogLevel)

	db, err := sql.Open("pgx", cfg.RecordingsDatabaseURL)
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

// parse parses the serve flags. It returns -1 when the caller should carry on, or an
// exit code to return immediately: 0 for an explicit -h/-help, 2 for a malformed flag
// or a stray non-flag argument.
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

// newLogger returns the process-wide JSON logger: one JSON object per line on stdout
// at the configured level. Logs go to stdout rather than stderr so the container log
// stream is a single ordered sequence.
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

// missingFiles returns the paths that do not exist. A path that exists but cannot be read is
// not "missing": it is a broken secret, and loading it reports the real problem.
func missingFiles(paths ...string) []string {
	var out []string
	for _, p := range paths {
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			out = append(out, p)
		}
	}
	return out
}

// readSecretFile reads a one-line secret from a mounted file and trims the trailing
// newline. An empty file is an error: a blank key would only fail later, on the first
// upload, with a less useful message.
func readSecretFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return v, nil
}

// buildCDN assembles the CDN syncer, or returns nil (CDN off, Patch serves everything) when
// the credentials cannot be read or the endpoint is unusable. Config has already checked the
// settings are well formed; what can still fail here is the environment, such as a key file
// the container user cannot read, and that must not stop Patch from serving.
func buildCDN(cfg config.Config, blobs *blob.Root, holder *manifest.Holder, log *slog.Logger) *cdn.Syncer {
	accessKey, err := readSecretFile(cfg.CDNAccessKeyFile)
	if err != nil {
		log.Error("cdn disabled: access key unusable", slog.Any("error", err))
		return nil
	}
	secretKey, err := readSecretFile(cfg.CDNSecretKeyFile)
	if err != nil {
		log.Error("cdn disabled: secret key unusable", slog.Any("error", err))
		return nil
	}
	store, err := cdn.NewR2(cfg.CDNEndpoint, cfg.CDNBucket, accessKey, secretKey)
	if err != nil {
		log.Error("cdn disabled: store unusable", slog.Any("error", err))
		return nil
	}
	log.Info("cdn enabled",
		slog.String("bucket", cfg.CDNBucket),
		slog.String("public_base", cfg.CDNPublicBase),
		slog.Any("channels", cfg.CDNChannels),
		slog.Bool("redirect", cfg.CDNRedirect))
	return &cdn.Syncer{
		Store:       store,
		Blobs:       blobs,
		Holder:      holder,
		Channels:    cfg.CDNChannels,
		PublicBase:  cfg.CDNPublicBase,
		Concurrency: int(cfg.CDNConcurrency),
		Redirect:    cfg.CDNRedirect,
		DisableFile: cfg.CDNDisableFile,
		Log:         log,
	}
}
