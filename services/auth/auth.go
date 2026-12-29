// Command auth is the Otomo player-identity service: it owns player accounts, the
// Ed25519 signing keys, access-token issuance, and the JWKS that Gateway and every
// other service verify player tokens against.
//
// One binary, five commands. serve runs the HTTP service, migrate applies the embedded
// goose migrations, genkey generates the first signing key and registers it, key rotates
// and retires signing keys, and reap runs one retention sweep by hand (serve also sweeps
// on its own).
// Migrations and key generation are deliberately separate one-shot steps rather than
// startup work: a service that generated its key at startup would invalidate every
// outstanding token on every restart.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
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

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/server"
	"github.com/otomo-live/otomo/services/auth/internal/servicekey"
	"github.com/otomo-live/otomo/services/auth/internal/sharedlimit"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/token"
	"github.com/otomo-live/otomo/services/auth/migrations"
	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"
)

// version is the build identifier reported in the startup log line and as
// auth_build_info on /metrics. The Docker build stamps it with
// -X main.version=${GIT_SHA}; a plain `go build` leaves the "dev" default.
var version = "dev"

const (
	dbPingTimeout = 5 * time.Second

	usage = `usage: auth [command]

commands:
  serve    run the HTTP service (default)
  migrate  apply the embedded database migrations
  genkey   generate an Ed25519 signing key and register it in the database, and the
           device pepper at $AUTH_DEVICE_PEPPER_FILE when that file does not exist yet
  key rotate
           generate another signing key and register it, keeping the current ones active
  key retire -kid <kid>
           deactivate a signing key; refuses the only active key and the key this
           configuration signs with
  reap     run one retention sweep of refresh tokens, creation budgets and login events

Every copy rebuilds the JWKS from signing_key once a minute and exports it when it
changed, so key rotate and key retire reach every copy within a minute. Send auth
SIGHUP to rebuild and export at once.

flags for genkey:
  -kid     signing key ID (default: auth-<current UTC date>)
  -out     path to write the PKCS#8 PEM private key (default: $AUTH_SIGNING_KEY_PATH)
  -pepper  write only the device pepper at $AUTH_DEVICE_PEPPER_FILE; for a host that
           already has its signing key. Refuses to overwrite an existing pepper.

flags for key rotate:
  -kid     signing key ID (default: auth-<current UTC time>)
  -out     path to write the PKCS#8 PEM private key (default: $AUTH_SIGNING_KEY_PATH.new)
`
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run dispatches the first argument to a subcommand and returns its process exit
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
	case "genkey":
		return runGenkey(args[1:])
	case "key":
		return runKey(args[1:])
	case "reap":
		return runReap(args[1:])
	default:
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
}

// runServe runs the HTTP service until the process is signalled, then shuts both
// listeners down within cfg.ShutdownTimeout.
//
// Startup is fail-fast and ordered. Everything the service needs to serve is checked
// before the readiness flag is set: the device pepper must load, Postgres must answer,
// the key file must parse, and the file's public key must have an active signing_key
// row. A misconfigured container therefore fails loudly at startup instead of serving
// 500s or, worse, tokens signed by a key no verifier can find.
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
	log.Info("auth starting",
		slog.String("version", version),
		slog.String("listen_addr", cfg.ListenAddr),
		slog.String("metrics_addr", cfg.MetricsAddr),
		slog.String("issuer", cfg.Issuer),
		slog.String("audience", cfg.Audience),
	)

	// R26: the quota can be turned off, but never silently.
	if cfg.CreateQuotaPerIPHour == 0 {
		log.Warn("AUTH_CREATE_QUOTA_PER_IP_HOUR is 0: account creation is not limited per address")
	} else if len(cfg.TrustedProxies) == 0 {
		// Behind the gateway every request's socket peer is the gateway, so without its
		// address here every player shares one creation budget.
		log.Warn("AUTH_TRUSTED_PROXIES is empty: the creation quota is charged to each request's socket peer",
			slog.Int("per_ip_hour", cfg.CreateQuotaPerIPHour))
	}

	// The pepper first, before anything that needs a network: a deployment without one
	// would key every device login on a different value and strand its players.
	devicePepper, err := pepper.Load(cfg.DevicePepperFile, log)
	if err != nil {
		log.Error("cannot load the device pepper", slog.Any("error", err))
		return 1
	}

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

	priv, err := token.Load(cfg.SigningKeyPath)
	if err != nil {
		log.Error("cannot load signing key", slog.Any("error", err))
		return 1
	}
	pub := token.Public(priv)

	kid, err := db.FindActiveByPublicKey(bootCtx, pub)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			log.Error("signing key at AUTH_SIGNING_KEY_PATH has no active row in signing_key; run `auth genkey`",
				slog.String("path", cfg.SigningKeyPath))
		} else {
			log.Error("cannot look up the signing key", slog.Any("error", err))
		}
		return 1
	}

	// The JWKS is served from memory and exported to the file the verifiers trust,
	// both from one build, before the service reports ready (01-auth R4, R33).
	jwks := &token.JWKSCache{}
	keyCount, err := publishJWKS(bootCtx, db, jwks, cfg.JWKSExportPath)
	if err != nil {
		log.Error("cannot publish the JWKS", slog.Any("error", err))
		return 1
	}
	if cfg.JWKSExportPath != "" {
		log.Info("jwks exported", slog.String("path", cfg.JWKSExportPath), slog.Int("keys", keyCount))
	}
	cancelBoot()

	signer := &token.Signer{
		Kid:        kid,
		PrivateKey: priv,
		Issuer:     cfg.Issuer,
		Audience:   cfg.Audience,
		TTL:        cfg.AccessTokenTTL,
	}

	steam := newSteamProvider(cfg, log)
	google := newGoogleProvider(cfg, log)
	apple := newAppleProvider(cfg, log)
	oauthProviders := newOAuthProviders(cfg, log)

	// The internal API (design/21 §9): off, and said so, without a Session key; a key file
	// that is named but unusable is a deployment mistake, so it stops the start.
	var serviceKeys *servicekey.Keys
	switch {
	case cfg.SessionKeyFile == "" || cfg.InternalAddr == "":
		log.Info("internal API listener is off: AUTH_INTERNAL_ADDR or AUTH_SESSION_KEY_FILE is empty, so staff pages show linked accounts as unavailable")
	default:
		serviceKeys, err = servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleSession: cfg.SessionKeyFile})
		if err != nil {
			log.Error("cannot load the internal API's service keys", slog.Any("error", err))
			return 1
		}
		log.Info("internal API listener is on", slog.String("addr", cfg.InternalAddr))
	}

	// The ops gates: hold ops's snapshot. Until the first answer the gate is
	// unarmed, and a failed fetch keeps what is held.
	gateMetrics := server.NewGateMetrics()
	gate, err := enforcer.New(cfg.Gate, enforcer.Deps{Metrics: gateMetrics, Logger: log, RequestID: api.RequestID})
	if err != nil {
		log.Error("gate unusable at startup", slog.Any("error", err))
		return 1
	}
	go gate.Run(ctx)

	providerLimit, err := sharedLimit(ctx, cfg, log)
	if err != nil {
		log.Error("cannot configure the shared rate limit", slog.Any("error", err))
		return 1
	}

	srv := server.New(cfg, server.Deps{
		JWKS:         jwks,
		Signer:       signer,
		Logins:       db,
		Refresh:      db,
		Sessions:     db,
		Accounts:     db,
		Identities:   db,
		SignIns:      db,
		Subjects:     db,
		Steam:        steam,
		Google:       google,
		OAuth:        oauthProviders,
		Apple:        apple,
		Pepper:       devicePepper,
		Ready:        db.Ready,
		Version:      version,
		JWKSKeyCount: keyCount,
		Logger:       log,
		Gate:         gate,
		Collectors:   gateMetrics.Collectors(),
		ServiceKeys:  serviceKeys,

		// Nil unless AUTH_VALKEY_URL is set.
		ProviderLimit: providerLimit,
	})
	srv.SetReady(true)

	// The JWKS is rebuilt from the active signing_key rows every jwksReloadEvery, and
	// swapped and re-exported only when it changed, so a key added or retired by any
	// copy (or by SQL) reaches every copy without a restart or a signal per copy
	// (design/38-replica-audit.md, auth). SIGHUP still rebuilds and re-exports at once.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go reloadLoop(ctx, hup, jwksReloadEvery, func(signalled bool) {
		rctx, cancel := context.WithTimeout(ctx, dbPingTimeout)
		defer cancel()
		n, changed, err := rebuildJWKS(rctx, db, jwks, cfg.JWKSExportPath, signalled)
		if err != nil {
			log.Error("jwks rebuild failed; the previous document is still served and exported", slog.Any("error", err))
			return
		}
		if !changed {
			return
		}
		srv.SetJWKSKeyCount(n)
		log.Info("jwks rebuilt", slog.Int("keys", n), slog.String("path", cfg.JWKSExportPath), slog.Bool("signalled", signalled))
	})

	// R30: the reaper sweeps every AUTH_REAPER_INTERVAL. Every replica runs the loop;
	// the advisory lock lets one of them sweep at a time.
	go reapEvery(ctx, cfg.ReaperInterval, func() { sweep(ctx, db, cfg, log) })

	if err := srv.Run(ctx); err != nil {
		log.Error("listener stopped with an error", slog.Any("error", err))
		return 1
	}
	log.Info("shutdown complete")
	return 0
}

// runMigrate applies the embedded goose migrations and returns.
//
// It opens its own database/sql handle rather than the pgx pool, because goose wants
// a *sql.DB and this runs as a one-shot command, never alongside serve. Applying the
// same migrations twice is a no-op: goose tracks applied versions in its own table.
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

// runGenkey generates an Ed25519 key, writes it as a PKCS#8 PEM file with 0600
// permissions, inserts the matching signing_key row, and prints the kid and path.
// Then, when AUTH_DEVICE_PEPPER_FILE is set and names no file yet, it writes the
// device pepper there and prints that path too.
//
// A file that already exists at -out is never overwritten, and neither is a pepper:
// replacing one strands every device binding written under it.
func runGenkey(args []string) int {
	flags := flag.NewFlagSet("genkey", flag.ContinueOnError)
	kid := flags.String("kid", "auth-"+time.Now().UTC().Format("2006-01-02"), "signing key ID")
	out := flags.String("out", "", "path to write the PKCS#8 PEM private key")
	pepperOnly := flags.Bool("pepper", false, "write only the device pepper")
	if code := parse(flags, args); code >= 0 {
		return code
	}

	cfg, err := config.Load(config.ModeGenkey)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := newLogger(cfg.LogLevel)

	if *pepperOnly {
		if cfg.DevicePepperFile == "" {
			fmt.Fprintln(os.Stderr, "genkey: -pepper needs AUTH_DEVICE_PEPPER_FILE")
			return 2
		}
		if err := pepper.Generate(cfg.DevicePepperFile); err != nil {
			fmt.Fprintf(os.Stderr, "genkey: %v\n", err)
			return 1
		}
		fmt.Printf("pepper: %s\n", cfg.DevicePepperFile)
		return 0
	}

	path := *out
	if path == "" {
		path = cfg.SigningKeyPath
	}
	if path == "" {
		fmt.Fprintln(os.Stderr, "genkey: -out is required when AUTH_SIGNING_KEY_PATH is unset")
		return 2
	}
	if *kid == "" {
		fmt.Fprintln(os.Stderr, "genkey: -kid must not be empty")
		return 2
	}
	if code := writeNewKey(log, cfg, "genkey", *kid, path); code != 0 {
		return code
	}

	// The pepper comes second so that a run which fails on the key leaves nothing
	// half-made. An existing pepper is left exactly as it is.
	if cfg.DevicePepperFile != "" {
		if _, err := os.Stat(cfg.DevicePepperFile); errors.Is(err, fs.ErrNotExist) {
			if err := pepper.Generate(cfg.DevicePepperFile); err != nil {
				fmt.Fprintf(os.Stderr, "genkey: the signing key was written, but the pepper was not: %v\n", err)
				return 1
			}
			fmt.Printf("pepper: %s\n", cfg.DevicePepperFile)
		} else if err != nil {
			fmt.Fprintf(os.Stderr, "genkey: cannot stat %s: %v\n", cfg.DevicePepperFile, err)
			return 1
		}
	}
	return 0
}

// writeNewKey generates a key, writes it to path, registers it as active and prints the
// kid and path. It never overwrites a file. The private key is written before the row
// is inserted and removed again if that insert fails, so a failed run leaves no orphan
// key on disk and can be retried with the same kid.
func writeNewKey(log *slog.Logger, cfg config.Config, cmd, kid, path string) int {
	if _, err := os.Stat(path); err == nil {
		fmt.Fprintf(os.Stderr, "%s: %s already exists; refusing to overwrite it\n", cmd, path)
		return 1
	} else if !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "%s: cannot stat %s: %v\n", cmd, path, err)
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), dbPingTimeout)
	defer cancel()

	db, err := store.NewPool(ctx, cfg)
	if err != nil {
		log.Error("postgres unusable", slog.Any("error", err))
		return 1
	}
	defer db.Close()

	pub, priv, err := token.Generate()
	if err != nil {
		log.Error("cannot generate a key", slog.Any("error", err))
		return 1
	}
	if err := token.Write(path, priv); err != nil {
		log.Error("cannot write the key file", slog.Any("error", err))
		return 1
	}
	if err := db.InsertSigningKey(ctx, kid, pub); err != nil {
		// Leave no private key on disk that no `signing_key` row refers to:
		// the operator must be able to rerun with the same kid.
		if rmErr := os.Remove(path); rmErr != nil {
			log.Error("cannot remove the key file after a failed insert",
				slog.String("path", path), slog.Any("error", rmErr))
		}
		log.Error("cannot register the signing key; the key file was removed so this can be retried",
			slog.String("kid", kid), slog.Any("error", err))
		return 1
	}

	fmt.Printf("kid:  %s\npath: %s\n", kid, path)
	return 0
}

// runKey dispatches `auth key <rotate|retire>`.
func runKey(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "rotate":
			return runKeyRotate(args[1:])
		case "retire":
			return runKeyRetire(args[1:])
		}
	}
	fmt.Fprint(os.Stderr, usage)
	return 2
}

// runKeyRotate adds a signing key and leaves every other key active, so tokens signed
// by the current key keep verifying while the new one is published. It does not touch
// the running service: deploy/README.md has the order of the steps.
func runKeyRotate(args []string) int {
	flags := flag.NewFlagSet("key rotate", flag.ContinueOnError)
	kid := flags.String("kid", "auth-"+time.Now().UTC().Format("20060102-150405"), "signing key ID")
	out := flags.String("out", "", "path to write the PKCS#8 PEM private key")
	if code := parse(flags, args); code >= 0 {
		return code
	}

	cfg, err := config.Load(config.ModeGenkey)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	path := *out
	if path == "" && cfg.SigningKeyPath != "" {
		path = cfg.SigningKeyPath + ".new"
	}
	if path == "" {
		fmt.Fprintln(os.Stderr, "key rotate: -out is required when AUTH_SIGNING_KEY_PATH is unset")
		return 2
	}
	if *kid == "" {
		fmt.Fprintln(os.Stderr, "key rotate: -kid must not be empty")
		return 2
	}
	return writeNewKey(newLogger(cfg.LogLevel), cfg, "key rotate", *kid, path)
}

// runKeyRetire deactivates a signing key. Tokens it signed stop verifying once the JWKS
// is rebuilt and the verifiers reload it.
//
// It refuses the key AUTH_SIGNING_KEY_PATH holds: serve would go on signing with a key
// no verifier has, and would not start again. An emergency retirement moves the service
// to the new key first.
func runKeyRetire(args []string) int {
	flags := flag.NewFlagSet("key retire", flag.ContinueOnError)
	kid := flags.String("kid", "", "signing key ID to retire")
	if code := parse(flags, args); code >= 0 {
		return code
	}
	if *kid == "" {
		fmt.Fprintln(os.Stderr, "key retire: -kid is required")
		return 2
	}

	cfg, err := config.Load(config.ModeGenkey)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := newLogger(cfg.LogLevel)

	ctx, cancel := context.WithTimeout(context.Background(), dbPingTimeout)
	defer cancel()

	db, err := store.NewPool(ctx, cfg)
	if err != nil {
		log.Error("postgres unusable", slog.Any("error", err))
		return 1
	}
	defer db.Close()

	if cfg.SigningKeyPath != "" {
		if priv, err := token.Load(cfg.SigningKeyPath); err == nil {
			current, err := db.FindActiveByPublicKey(ctx, token.Public(priv))
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				log.Error("cannot look up the signing key", slog.Any("error", err))
				return 1
			}
			if err == nil && current == *kid {
				fmt.Fprintf(os.Stderr, "key retire: %s is the key at %s; move the service to the new key first\n",
					*kid, cfg.SigningKeyPath)
				return 1
			}
		}
	}

	if err := db.RetireSigningKey(ctx, *kid); err != nil {
		fmt.Fprintf(os.Stderr, "key retire: %v\n", err)
		return 1
	}
	fmt.Printf("retired: %s\n", *kid)
	return 0
}

// runReap runs one retention sweep and returns: the by-hand form of the loop inside
// serve, for an operator or the 01-auth §13 item 15 check.
func runReap(args []string) int {
	flags := flag.NewFlagSet("reap", flag.ContinueOnError)
	if code := parse(flags, args); code >= 0 {
		return code
	}
	cfg, err := config.Load(config.ModeReap)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := newLogger(cfg.LogLevel)

	ctx, cancel := context.WithTimeout(context.Background(), reapTimeout)
	defer cancel()
	db, err := store.NewPool(ctx, cfg)
	if err != nil {
		log.Error("postgres unusable", slog.Any("error", err))
		return 1
	}
	defer db.Close()
	if !sweep(ctx, db, cfg, log) {
		return 1
	}
	return 0
}

// reapTimeout bounds one sweep, so a lock wait or a slow delete cannot pin the reaper.
const reapTimeout = 5 * time.Minute

// sweep runs one reaper pass and logs what it deleted, or that another replica held
// the lock. It reports false on an error.
func sweep(ctx context.Context, db *store.DB, cfg config.Config, log *slog.Logger) bool {
	ctx, cancel := context.WithTimeout(ctx, reapTimeout)
	defer cancel()
	res, err := db.Reap(ctx, store.ReapInput{
		Now:                   time.Now(),
		RefreshRetention:      cfg.RefreshRetention,
		LoginEventRetention:   cfg.LoginEventRetention,
		CreateBudgetRetention: cfg.CreateBudgetRetention,
		Grace:                 cfg.RefreshReuseGrace,
	})
	if err != nil {
		log.Error("reaper sweep failed", slog.Any("error", err))
		return false
	}
	if !res.Ran {
		log.Info("reaper skipped: another replica holds the lock")
		return true
	}
	log.Info("reaper swept",
		slog.Int64("refresh_tokens", res.RefreshTokens),
		slog.Int64("create_budgets", res.Budgets),
		slog.Int64("login_events", res.Events),
		slog.Int64("provider_credentials", res.Credentials),
	)
	return true
}

// newSteamProvider builds the Steam provider from cfg (design/21 §3.4). Steam is off,
// not broken, when the app id or the key is missing: its routes answer 503
// provider_not_configured and readiness is unaffected. One of the two without the
// other is almost certainly a mistake, so it is a warning rather than an info line.
func newSteamProvider(cfg config.Config, log *slog.Logger) *identity.Steam {
	key, keyState := readSecretFile(cfg.SteamWebAPIKeyFile)
	switch {
	case cfg.SteamAppID == "" && key == "":
		log.Info("steam sign-in is not configured: AUTH_STEAM_APP_ID and the key in AUTH_STEAM_WEBAPI_KEY_FILE are both empty")
	case cfg.SteamAppID == "":
		log.Warn("steam sign-in is off: a publisher key is present but AUTH_STEAM_APP_ID is empty")
	case key == "":
		log.Warn("steam sign-in is off: AUTH_STEAM_APP_ID is set but the publisher key file is "+keyState,
			slog.String("path", cfg.SteamWebAPIKeyFile))
	default:
		log.Info("steam sign-in is configured", slog.String("app_id", cfg.SteamAppID), slog.String("api_url", cfg.SteamAPIURL))
	}
	return identity.NewSteam(identity.SteamSettings{
		APIURL:          cfg.SteamAPIURL,
		AppID:           cfg.SteamAppID,
		Key:             key,
		Identity:        cfg.SteamIdentity,
		Timeout:         cfg.SteamTimeout,
		ReplayWindow:    cfg.SteamTicketReplayWindow,
		RefuseVACBanned: cfg.SteamRefuseVACBanned,
	}, nil, log)
}

// newGoogleProvider builds the Google provider from cfg (design/21 §3.4). Like Steam it is
// off, not broken, without both its client id and its secret.
func newGoogleProvider(cfg config.Config, log *slog.Logger) *identity.OAuth {
	secret, state := readSecretFile(cfg.GoogleClientSecretFile)
	logProviderState(log, "google", cfg.GoogleClientID, secret, state, "AUTH_GOOGLE_CLIENT_ID", cfg.GoogleClientSecretFile)
	return identity.NewGoogle(cfg.GoogleClientID, secret, cfg.GoogleTokenURL, cfg.GoogleJWKSURL, cfg.GoogleTimeout, nil, log)
}

// newAppleProvider builds Sign in with Apple from cfg. It is off, not broken, without a
// client id: its routes answer 503 provider_not_configured.
func newAppleProvider(cfg config.Config, log *slog.Logger) *identity.Apple {
	if len(cfg.AppleClientIDs) == 0 {
		log.Info("apple sign-in is not configured: AUTH_APPLE_CLIENT_IDS is empty", slog.String("provider", identity.MethodApple))
	} else {
		log.Info("apple sign-in is configured", slog.String("provider", identity.MethodApple),
			slog.Int("client_ids", len(cfg.AppleClientIDs)), slog.Bool("require_nonce", cfg.AppleRequireNonce))
	}
	return identity.NewApple(identity.AppleSettings{
		ClientIDs: cfg.AppleClientIDs, JWKSURL: cfg.AppleJWKSURL,
		Timeout: cfg.AppleTimeout, RequireNonce: cfg.AppleRequireNonce,
	}, nil, log)
}

// newOAuthProviders builds the generic OAuth 2.0 / OIDC providers named in
// AUTH_OAUTH_PROVIDERS. One without a client id or secret is registered but off, and
// answers 503 provider_not_configured.
func newOAuthProviders(cfg config.Config, log *slog.Logger) []*identity.OAuth {
	var out []*identity.OAuth
	for _, p := range cfg.OAuthProviders {
		secret, state := readSecretFile(p.SecretFile)
		if p.DisabledReason != "" {
			log.Warn(p.Name+" sign-in is off: its configuration is incomplete ("+p.DisabledReason+"); device login and the other providers are unaffected",
				slog.String("provider", p.Name))
		} else {
			logProviderState(log, p.Name, p.ClientID, secret, state, "AUTH_OAUTH_"+strings.ToUpper(p.Name)+"_CLIENT_ID", p.SecretFile)
		}
		out = append(out, identity.NewOAuth(identity.OAuthSettings{
			Method: p.Name, Label: p.Label, ClientID: p.ClientID, ClientSecret: secret,
			TokenURL: p.TokenURL, TokenAuth: p.TokenAuth, UserinfoURL: p.UserinfoURL, SubjectField: p.SubjectField,
			JWKSURL: p.JWKSURL, Issuers: p.Issuers, RedirectURIs: p.RedirectURIs,
			AllowLoopback: p.AllowLoopback, Timeout: p.Timeout, Disabled: p.DisabledReason != "",
		}, nil, log))
	}
	return out
}

// logProviderState says at startup whether a client-credential provider is on, naming the
// missing setting. Neither the client id nor the secret is logged.
func logProviderState(log *slog.Logger, name, clientID, secret, secretState, idVar, secretPath string) {
	switch {
	case clientID == "" && secret == "":
		log.Info(name+" sign-in is not configured: "+idVar+" and its client secret file are both empty", slog.String("provider", name))
	case clientID == "":
		log.Warn(name+" sign-in is off: a client secret is present but "+idVar+" is empty", slog.String("provider", name))
	case secret == "":
		log.Warn(name+" sign-in is off: "+idVar+" is set but the client secret file is "+secretState,
			slog.String("provider", name), slog.String("path", secretPath))
	default:
		log.Info(name+" sign-in is configured", slog.String("provider", name))
	}
}

// readSecretFile returns the trimmed contents of a provider secret file and, when it is
// empty, why: "not set", "missing", "unreadable" or "empty". A missing file is the same
// as an empty one (design/21 §3.4); the value is never logged.
func readSecretFile(path string) (string, string) {
	if path == "" {
		return "", "not set"
	}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", "missing"
	case err != nil:
		return "", "unreadable"
	}
	v := strings.TrimSpace(string(raw))
	if v == "" {
		return "", "empty"
	}
	return v, ""
}

// reapEvery calls sweep once per interval until ctx ends.
func reapEvery(ctx context.Context, interval time.Duration, sweep func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sweep()
		}
	}
}

// parse parses a subcommand's flags. It returns -1 when the caller should carry on,
// or an exit code to return immediately: 0 for an explicit -h/-help, 2 for a
// malformed flag or a stray non-flag argument.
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

// newLogger returns the process-wide JSON logger: one JSON object per line on
// stdout at the configured level. Logs go to stdout rather than stderr so the
// container log stream is a single ordered sequence.
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

// activeKeyLister is the one query a JWKS build needs. *store.DB satisfies it.
type activeKeyLister interface {
	ListActiveSigningKeys(ctx context.Context) ([]store.SigningKey, error)
}

// publishJWKS builds the JWKS from the active signing keys, writes it to exportPath
// (when set) and swaps it into cache, and returns the number of keys. The file is
// written before the cache is swapped, and a failure at any step leaves both the
// served document and the file as they were, so the endpoint and the file only ever
// change together and stay byte-identical (01-auth R33).
func publishJWKS(ctx context.Context, keys activeKeyLister, cache *token.JWKSCache, exportPath string) (int, error) {
	n, _, err := rebuildJWKS(ctx, keys, cache, exportPath, true)
	return n, err
}

// jwksReloadEvery is how often each copy rebuilds its JWKS on its own. With several
// copies a SIGHUP reaches one of them; this bounds how long the others serve, export
// and verify against the previous key set (design/38-replica-audit.md, auth).
const jwksReloadEvery = time.Minute

// rebuildJWKS is publishJWKS that, unless force is set, leaves the cache and the file
// alone when the rebuilt document is byte-identical to the one served, so the periodic
// reload neither rewrites the shared export file nor logs once a minute. It reports
// whether it published. The document is deterministic (keys sorted by kid), so every
// copy builds the same bytes from the same rows.
func rebuildJWKS(ctx context.Context, keys activeKeyLister, cache *token.JWKSCache, exportPath string, force bool) (int, bool, error) {
	active, err := keys.ListActiveSigningKeys(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("list active signing keys: %w", err)
	}
	if len(active) == 0 {
		return 0, false, errors.New("no active signing key; refusing to publish an empty JWKS")
	}
	raw, err := token.BuildJWKS(publicKeys(active))
	if err != nil {
		return 0, false, fmt.Errorf("build the JWKS document: %w", err)
	}
	if !force && bytes.Equal(raw, cache.Bytes()) {
		return len(active), false, nil
	}
	if exportPath != "" {
		if err := token.WriteJWKSFile(exportPath, raw); err != nil {
			return 0, false, err
		}
	}
	cache.Swap(raw)
	return len(active), true, nil
}

// reloadLoop calls reload(true) once per value received on sig and reload(false) every
// interval, until ctx ends. One goroutine runs both, so two rebuilds never race to swap
// the cache; signals that arrive while a reload is running coalesce in the channel's
// one-slot buffer.
func reloadLoop(ctx context.Context, sig <-chan os.Signal, interval time.Duration, reload func(signalled bool)) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sig:
			reload(true)
		case <-tick.C:
			reload(false)
		}
	}
}

// publicKeys converts stored signing_key rows into the JWKS builder's input type.
func publicKeys(keys []store.SigningKey) []token.PublicKey {
	out := make([]token.PublicKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, token.PublicKey{Kid: k.Kid, Key: ed25519.PublicKey(k.PublicKey)})
	}
	return out
}

// sharedLimit connects the provider routes' limiter to Valkey when AUTH_VALKEY_URL is set (nil otherwise: the
// limiter stays in-process). The connection is made in the background and retried, so
// Auth starts while Valkey is down; until it connects, and whenever it stops answering,
// each copy uses its own in-process bucket (design/38-replica-audit.md §4).
func sharedLimit(ctx context.Context, cfg config.Config, log *slog.Logger) (*sharedlimit.Shared, error) {
	if cfg.ValkeyURL == "" {
		return nil, nil
	}
	vk, err := sharedlimit.Connect(ctx, cfg.ValkeyURL, func(msg string, err error) {
		if err != nil {
			log.Warn(msg, slog.Any("error", err))
			return
		}
		log.Info(msg)
	})
	if err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		vk.Close()
	}()
	return sharedlimit.New(vk, "rl:auth:provider:", sharedlimit.Options{
		OnChange: func(degraded bool, err error) {
			if degraded {
				log.Warn("provider rate limit falling back to the in-process bucket", slog.Any("error", err))
				return
			}
			log.Info("provider rate limit back on valkey")
		},
	}), nil
}
