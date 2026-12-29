package main

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"gateway/gateway/internal/apierr"
	"gateway/gateway/internal/authn"
	"gateway/gateway/internal/config"
	"gateway/gateway/internal/gatemw"
	"gateway/gateway/internal/obslog"
	"gateway/gateway/internal/proxy"
	"gateway/gateway/internal/ratelimit"
	"gateway/gateway/internal/router"
	"gateway/gateway/internal/server"
	"gateway/gateway/modules"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"
)

var version = "dev"

func main() {
	obslog.Init()

	cfg, err := config.Load()
	if err != nil {
		slog.Error("configuration error", "err", err)
		os.Exit(1)
	}

	slog.Info("gateway starting",
		"version", version,
		"listen", cfg.ListenAddr,
		"metrics", cfg.MetricsAddr,
	)

	// No switch: this binary serves the player routes, and the admin and dev
	// edge is services/gateway_dev.
	routes := router.BuildRoutes()
	if cfg.ModuleRoutes {
		var names []string
		routes, names, err = moduleRoutes(routes, modules.FS)
		if err != nil {
			slog.Error("module manifest error", "err", err)
			os.Exit(1)
		}
		slog.Info("routes from module manifests", "modules", names)
	}

	reg := proxy.NewRegistry(cfg.Upstreams)
	routes = withoutAbsentOptional(routes, reg)
	if err := verifyUpstreams(routes, reg); err != nil {
		slog.Error("route/upstream mismatch", "err", err)
		os.Exit(1)
	}
	if err := verifyClasses(routes); err != nil {
		slog.Error("route/class mismatch", "err", err)
		os.Exit(1)
	}

	// main owns the signal handling: the same cancellation ends the listeners,
	// the JWKS clients' background refresh and the rate limiters' sweepers.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	publicMux, jwks, err := buildPublicMux(ctx, cfg, routes, reg)
	if err != nil {
		slog.Error("route/issuer mismatch", "err", err)
		os.Exit(1)
	}

	if err := server.Run(ctx, cfg, jwks.Ready, publicMux, jwks.NotReady); err != nil {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}
}

// loginPatterns lists the route patterns that get the stricter login rate
// limit. Techspec §6.4: "/auth/*" is the brute-force target on this service
// ("/admin-auth/*" is services/gateway_dev). A guard test asserts every entry
// is a real route, so a rename cannot silently drop the stricter limit.
//
// The table writes some /auth/ routes out on their own rows, to give them a route
// class. They keep the limit the prefix gave them.
var loginPatterns = map[string]bool{
	"/auth/":          true,
	"/auth/anonymous": true,
	"/auth/prototype": true,
	"/auth/account":   true,
	// design/21: listing and unlinking keep the login limit; the sign-in and link rows
	// are in providerPatterns.
	"/auth/identities":          true,
	"/auth/identities/{method}": true,
	// The provider list is a read before signing in, on the login limit like the prefix.
	"/auth/providers": true,
}

// providerPatterns lists the Steam and Google sign-in and link routes, which get a
// bucket of their own instead of the login one (design/21 §7): each costs Auth an
// outbound call, and the login bucket's burst of 10 would refuse most of a room of
// players behind one address pressing "Sign in with Steam" together. A guard test
// asserts every entry is a real route.
var providerPatterns = map[string]bool{
	"/auth/steam":                       true,
	"/auth/identities/steam":            true,
	"/auth/google":                      true,
	"/auth/identities/google":           true,
	"/auth/oauth/{provider}":            true,
	"/auth/identities/oauth/{provider}": true,
	"/auth/apple":                       true,
	"/auth/identities/apple":            true,
}

// matchPatterns lists the matchmaker's route patterns, which get a rate-limit
// bucket of their own (03-matchmaker §8.4, design/19 MG-2): a client polling its
// queue status must never spend the budget its /events long-poll and heartbeats
// need, nor be starved by them. A guard test asserts every matchmaker row is
// here and every entry is a real route.
var matchPatterns = map[string]bool{
	"/api/player/match":           true,
	"/api/player/match/":          true,
	"/api/player/match/regions":   true,
	"/api/player/match/latencies": true,
}

// telemetryPatterns lists the telemetry service's route patterns, which get a rate-limit bucket of
// their own (design/36): a client flushing an offline queue must not spend the budget a session needs.
// A guard test asserts every telemetry row is here and every entry is a real route.
var telemetryPatterns = map[string]bool{
	"/api/player/telemetry/batch": true,
	"/api/player/telemetry/crash": true,
}

// rateLimitName is the bucket a route pattern is limited by. The provider rows are checked
// before the login ones: they are under /auth/ too, and have a bucket of their own.
func rateLimitName(pattern string) string {
	switch {
	case providerPatterns[pattern]:
		return "provider"
	case loginPatterns[pattern]:
		return "login"
	case matchPatterns[pattern]:
		return "match"
	case telemetryPatterns[pattern]:
		return "telemetry"
	}
	return "general"
}

// moduleRoutes is the route table with each module manifest's routes in place of the
// compiled rows under its prefix (GATEWAY_MODULE_ROUTES). A manifest that does not
// validate, or a route whose declared bucket is not the one this gateway would give it, is
// a failed start: the bucket is chosen by pattern here, so a manifest that disagrees would
// be served under a limit its author did not ask for.
func moduleRoutes(base []router.Route, fsys fs.FS) ([]router.Route, []string, error) {
	mods, err := router.LoadModules(fsys, router.RateLimitNames)
	if err != nil {
		return nil, nil, err
	}
	var names []string
	for _, mod := range mods {
		names = append(names, mod.Manifest.Name)
		for _, r := range mod.Routes {
			declared := mod.RateLimits[r.MuxPattern()]
			if declared == "" {
				declared = "general"
			}
			if got := rateLimitName(r.Pattern); got != declared {
				return nil, nil, fmt.Errorf("module %s: route %s declares rate_limit %q, and this gateway limits it by %q",
					mod.Manifest.Name, r.MuxPattern(), declared, got)
			}
		}
	}
	routes, err := router.WithModules(base, mods)
	return routes, names, err
}

// buildPublicMux builds everything behind the public listener from the config,
// route table and proxy registry: the JWKS registry (started on ctx), the two
// per-IP rate limiters (sweepers stopped by ctx), the ops gate's snapshot client
// (started on ctx) and the route mux. main uses
// it, and so do the tests, so both exercise the same wiring.
func buildPublicMux(ctx context.Context, cfg *config.Config, routes []router.Route, reg *proxy.Registry) (*http.ServeMux, *authn.Registry, error) {
	// One JWKS client per authentication domain this route table actually uses:
	// the player domain, plus the staff domain for the two dev/staging manifest
	// routes. Both are in the table, so /readyz waits on both.
	sources, issuers := jwksSources(cfg, router.UsedGroups(routes))
	if err := verifyIssuers(routes, issuers, sources); err != nil {
		return nil, nil, err
	}
	logPlayerSource(cfg)

	jwks := authn.NewRegistryFromSources(sources)
	jwks.Start(ctx)

	generalRL := ratelimit.New(cfg.RateLimitRPS, cfg.RateLimitBurst)
	generalRL.StartSweeper(ctx, cfg.SweepInterval, cfg.MaxIdleAge)
	loginRL := ratelimit.New(cfg.LoginRateLimitRPS, cfg.LoginRateLimitBurst)
	loginRL.StartSweeper(ctx, cfg.SweepInterval, cfg.MaxIdleAge)
	matchRL := ratelimit.New(cfg.MatchRateLimitRPS, cfg.MatchRateLimitBurst)
	matchRL.StartSweeper(ctx, cfg.SweepInterval, cfg.MaxIdleAge)
	providerRL := ratelimit.New(cfg.ProviderRateLimitRPS, cfg.ProviderRateLimitBurst)
	providerRL.StartSweeper(ctx, cfg.SweepInterval, cfg.MaxIdleAge)
	telemetryRL := ratelimit.New(cfg.TelemetryRateLimitRPS, cfg.TelemetryRateLimitBurst)
	telemetryRL.StartSweeper(ctx, cfg.SweepInterval, cfg.MaxIdleAge)
	limiters := map[string]*ratelimit.Limiter{
		"general": generalRL, "login": loginRL, "match": matchRL, "provider": providerRL, "telemetry": telemetryRL,
	}
	// A module manifest names its bucket from router.RateLimitNames, so that list must be
	// these limiters exactly.
	if len(limiters) != len(router.RateLimitNames) {
		return nil, nil, fmt.Errorf("router.RateLimitNames %v does not match the gateway's %d buckets", router.RateLimitNames, len(limiters))
	}
	for _, name := range router.RateLimitNames {
		if limiters[name] == nil {
			return nil, nil, fmt.Errorf("router.RateLimitNames names %q, which the gateway has no bucket for", name)
		}
	}
	if err := shareLimits(ctx, cfg, limiters); err != nil {
		return nil, nil, err
	}

	// /readyz does not wait for this: with no snapshot the gate is unarmed and allows
	// (02-ops-gates §15), so an ops outage cannot hold the gateway down.
	gate, err := enforcer.New(cfg.Gate, enforcer.Deps{Metrics: gatemw.Metrics{}, Logger: slog.Default(), RequestID: apierr.RequestIDFrom})
	if err != nil {
		return nil, nil, err
	}
	go gate.Run(ctx)

	publicMux := http.NewServeMux()
	registerRoutes(publicMux, routes, reg, authn.RefuseFederated(authn.RequireGroup(jwks, issuers, cfg.JWTClockSkew)), gate, generalRL, loginRL, matchRL, providerRL, telemetryRL)
	return publicMux, jwks, nil
}

// jwksSources maps each authentication domain a route table uses onto its key
// source and expected identity.
//
// This lives in main because it is the one place that already knows both the
// route table and the config, and neither of those should have to know the
// other: `router` stays a pure data package, and `config` stays a list of env
// vars rather than learning what a "player domain" is.
func jwksSources(cfg *config.Config, used map[router.Group]bool) (map[router.Group]authn.Source, map[router.Group]authn.Issuer) {
	srcs := make(map[router.Group]authn.Source, len(used))
	issuers := make(map[router.Group]authn.Issuer, len(used))
	for group := range used {
		switch group {
		case router.GroupPlayer:
			// The file is the player domain's trust root; the URL is for local
			// development, and loses to the file when both are set (01-auth §5.2).
			srcs[group] = authn.Source{File: cfg.PlayerJWKSFile, URL: cfg.PlayerJWKSURL}
			issuers[group] = authn.Issuer{Issuer: cfg.PlayerIssuer, Audience: cfg.PlayerAudience}
		case router.GroupStaff:
			srcs[group] = authn.Source{URL: cfg.StaffJWKSURL}
			issuers[group] = authn.Issuer{Issuer: cfg.StaffIssuer, Audience: cfg.StaffAudience}
		}
	}
	return srcs, issuers
}

// logPlayerSource says at startup which player key source is in force, and that the
// URL is ignored when a file is also configured.
func logPlayerSource(cfg *config.Config) {
	switch {
	case cfg.PlayerJWKSFile != "" && cfg.PlayerJWKSURL != "":
		slog.Warn("player jwks: both a file and a URL are configured; using the file, the URL is ignored",
			"file", cfg.PlayerJWKSFile, "url", cfg.PlayerJWKSURL)
	case cfg.PlayerJWKSFile != "":
		slog.Info("player jwks: using the file", "file", cfg.PlayerJWKSFile)
	default:
		slog.Warn("player jwks: fetching over HTTP; this is for local development only, set GATEWAY_PLAYER_JWKS_FILE in a deployment",
			"url", cfg.PlayerJWKSURL)
	}
}

// optionalUpstreams are the upstreams a gateway may run without. A route to one that is not
// configured is not registered, so its paths answer the catch-all COM-5 404 not_found and nothing
// else changes. Chat is the one: it is a newer surface, and a gateway started from an older .env
// must still start.
var optionalUpstreams = map[string]bool{"chat": true}

// withoutAbsentOptional drops the routes whose upstream is optional and not in the registry.
func withoutAbsentOptional(routes []router.Route, reg *proxy.Registry) []router.Route {
	out := make([]router.Route, 0, len(routes))
	for _, route := range routes {
		if optionalUpstreams[route.Upstream] && !reg.Has(route.Upstream) {
			continue
		}
		out = append(out, route)
	}
	return out
}

// verifyUpstreams asserts every route's Upstream key resolves to a proxy in
// the registry. Exit-worthy: an unknown upstream becomes a nil deref on the
// first matching request.
func verifyUpstreams(routes []router.Route, reg *proxy.Registry) error {
	for _, route := range routes {
		if !reg.Has(route.Upstream) {
			return fmt.Errorf("route %s %s: upstream %q not in registry",
				route.Method, route.Pattern, route.Upstream)
		}
	}
	return nil
}

// verifyClasses asserts every route names a class in the registry (02-ops-gates R26).
// Exit-worthy: forgetting to classify a route would otherwise leave it outside every
// window, and that must be a failed start rather than a surprise during one.
func verifyClasses(routes []router.Route) error {
	for _, route := range routes {
		if err := gatepolicy.CheckRoute(route.MuxPattern(), gatepolicy.Class(route.Class)); err != nil {
			return err
		}
	}
	return nil
}

// verifyIssuers asserts every protected route's domain has both a JWKS URL and
// an expected issuer/audience. Exit-worthy for the same reason verifyUpstreams
// is: a route whose domain has no key source would otherwise be registered with
// a middleware that has nothing to verify against. The middleware fails closed
// if it happens anyway, but a process that starts and 500s every request is
// harder to diagnose than one that refuses to start.
func verifyIssuers(routes []router.Route, issuers map[router.Group]authn.Issuer, srcs map[router.Group]authn.Source) error {
	for _, route := range routes {
		if route.Group == router.GroupPublic {
			continue
		}
		if src := srcs[route.Group]; src.URL == "" && src.File == "" {
			return fmt.Errorf("route %s: group %s has no JWKS file or URL configured",
				route.MuxPattern(), route.Group)
		}
		iss := issuers[route.Group]
		if iss.Issuer == "" || iss.Audience == "" {
			return fmt.Errorf("route %s: group %s has no expected issuer/audience configured",
				route.MuxPattern(), route.Group)
		}
	}
	return nil
}

// registerRoutes adds every route to the mux with the handler chain, plus a
// catch-all 404 in the COM-5 shape.
//
// Request-time order (outermost first): withGroup -> rateLimit -> auth -> gate -> proxy.
// withGroup is outermost so the group is already on the request info by the
// time the limiter or auth rejects, which is what labels a rejection's metric
// and log line with the domain it was rejected for. The limiter runs before
// auth so a flood of bad tokens is turned away before any signature check. The gate runs
// after auth because it needs the staff flag, and inside the limiter so a blocked client
// is still limited (02-ops-gates R35).
func registerRoutes(mux *http.ServeMux, routes []router.Route, reg *proxy.Registry, auth authn.Middleware, gate gatemw.Checker, generalRL, loginRL, matchRL, providerRL, telemetryRL *ratelimit.Limiter) {
	for _, route := range routes {
		handler := auth(route, gatemw.Wrap(gate, route, reg.HandlerFor(route)))
		rl := generalRL
		switch rateLimitName(route.Pattern) {
		case "provider":
			rl = providerRL
		case "login":
			rl = loginRL
		case "match":
			rl = matchRL
		case "telemetry":
			rl = telemetryRL
		}
		handler = rl.Wrap(handler)
		handler = withGroup(route.Group, handler)
		mux.Handle(route.MuxPattern(), handler)
	}

	// Catch-all: ServeMux has no NotFoundHandler, so "/" at lowest specificity
	// ensures unmatched paths return COM-5 JSON instead of plain text.
	mux.Handle("/", withGroup(router.GroupPublic, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apierr.WriteError(w, r, http.StatusNotFound, "not_found", "the requested path does not exist")
	})))
}

func withGroup(g router.Group, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obslog.SetGroup(r.Context(), g.String())
		next.ServeHTTP(w, r)
	})
}
