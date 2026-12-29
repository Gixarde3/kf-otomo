package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sync/errgroup"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/apierr"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/authn"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/config"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/envrelay"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/federation"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/obslog"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/proxy"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/ratelimit"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/rolekey"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/server"
)

var version = "dev"

func main() {
	obslog.Init()

	cfg, err := config.Load()
	if err != nil {
		slog.Error("configuration error", "err", err)
		os.Exit(1)
	}

	slog.Info("gateway_dev starting",
		"version", version,
		"listen", cfg.ListenAddr,
		"metrics", cfg.MetricsAddr,
	)

	// No switch here, and that is the point of the service: the route table is
	// this binary, not a value read out of the environment.
	routes := router.BuildRoutes()
	// The MCP route exists only when the agent profile's service is configured.
	routes = append(routes, router.AgentRoutes(cfg.Upstreams["mcp"] != nil)...)

	reg := proxy.NewRegistry(cfg.Upstreams)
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

	m, err := buildMuxes(ctx, cfg, routes, reg)
	if err != nil {
		slog.Error("route/issuer mismatch", "err", err)
		os.Exit(1)
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return server.Run(gctx, cfg, m.jwks.Ready, m.public) })
	if m.member != nil {
		// The member side of console federation: a second, mutual-TLS listener for the one console
		// this control plane enrolled with (design/48 §6).
		h := server.BuildPublicHandler(m.memberOuter(), nil)
		g.Go(func() error {
			return m.member.Serve(gctx, cfg.Federation.ListenAddr, h, cfg.ReadTimeout, cfg.WriteTimeout)
		})
	}
	if err := g.Wait(); err != nil {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}
}

// loginPatterns lists the route patterns that get the stricter login rate
// limit. Techspec §6.4: "/admin-auth/*" is the brute-force target on this
// service (the staff login, refresh, logout, mfa and onboard surface). A guard
// test asserts every entry is a real route, so a rename cannot silently drop
// the stricter limit.
var loginPatterns = map[string]bool{
	"/admin-auth/": true,
	// The MCP endpoint (compose profile agent) is an unauthenticated entry that makes
	// the MCP service call admin-auth, so it takes the brute-force limit too.
	"/mcp": true,
}

// unlimitedPatterns lists the route patterns that get no rate limiter at all.
// The /admin/ static SPA bundle is the one entry: one page load fetches dozens
// of hashed assets at once, so a per-IP bucket here would break the UI rather
// than stop abuse. A guard test asserts every entry is a real route.
var unlimitedPatterns = map[string]bool{
	"/admin/": true,
}

// buildPublicMux builds everything behind the public listener from the config,
// route table and proxy registry: the JWKS registry (started on ctx), the two
// per-IP rate limiters (sweepers stopped by ctx) and the route mux. main uses
// it, and so do the tests, so both exercise the same wiring.
func buildPublicMux(ctx context.Context, cfg *config.Config, routes []router.Route, reg *proxy.Registry) (*http.ServeMux, *authn.Registry, error) {
	m, err := buildMuxes(ctx, cfg, routes, reg)
	if err != nil {
		return nil, nil, err
	}
	return m.public, m.jwks, nil
}

// muxes is what buildMuxes assembles: the public listener's mux and, on a federation member, the
// member listener's pieces.
type muxes struct {
	public *http.ServeMux
	jwks   *authn.Registry
	// member and memberInner are set when GATEWAY_DEV_FEDERATION_LISTEN_ADDR is: memberInner is the
	// same route table as the public mux, without the refusal of federated tokens.
	member      *federation.Member
	memberInner *http.ServeMux
}

// memberOuter is the member listener's mux: every request goes through the federation checks, and
// only then into the route table.
func (m *muxes) memberOuter() *http.ServeMux {
	outer := http.NewServeMux()
	outer.Handle("/", m.member.Handler(m.memberInner))
	return outer
}

// buildMuxes is buildPublicMux with console federation's member side.
func buildMuxes(ctx context.Context, cfg *config.Config, routes []router.Route, reg *proxy.Registry) (*muxes, error) {
	// One JWKS client per authentication domain this route table actually uses:
	// the staff domain, the only domain here. It is in the table, so /readyz
	// waits on it.
	jwksURLs, issuers := jwksSources(cfg, router.UsedGroups(routes))
	if err := verifyIssuers(routes, issuers, jwksURLs); err != nil {
		return nil, err
	}

	// The keys this edge presents upstream for a route that says so. Fail-fast on
	// a set that cannot be read: a route whose key set is missing refuses every
	// caller, and finding that out at start-up beats finding it out from a 503 in
	// the console.
	keySets, err := loadKeySets(cfg, routes)
	if err != nil {
		return nil, err
	}

	jwks := authn.NewRegistry(jwksURLs)
	jwks.Start(ctx)

	generalRL := ratelimit.New(cfg.RateLimitRPS, cfg.RateLimitBurst)
	generalRL.StartSweeper(ctx, cfg.SweepInterval, cfg.MaxIdleAge)
	loginRL := ratelimit.New(cfg.LoginRateLimitRPS, cfg.LoginRateLimitBurst)
	loginRL.StartSweeper(ctx, cfg.SweepInterval, cfg.MaxIdleAge)
	if err := shareLimits(ctx, cfg, map[string]*ratelimit.Limiter{"general": generalRL, "login": loginRL}); err != nil {
		return nil, err
	}

	// Which environment this is, and which others it may relay to. With no
	// GATEWAY_DEV_ENVIRONMENTS_FILE the registry has no remotes and the relay routes are
	// not registered at all: single environment mode, as before.
	envs, err := loadEnvironments(cfg)
	if err != nil {
		return nil, err
	}
	relay := envrelay.New(envs, append(append([]router.Route{}, routes...), router.LocalRoutes()...))

	// Agent hand-off tokens are re-checked against admin-auth (authn/clicheck.go). With no
	// adminauth upstream configured the checker is nil and every CLI token is refused.
	// The relay verifies no token, so a CLI token sent to /env/<name>/... is checked by the
	// remote gateway against the remote admin-auth, not here.
	var cliCheck authn.CLIChecker
	if u, ok := cfg.Upstreams["adminauth"]; ok && u != nil {
		cliCheck = authn.NewHTTPCLIChecker(u)
	}
	// A service-account token is also held to its scope (authn/scope.go).
	auth := authn.WithServiceAccountScope(authn.RequireGroupWithCLICheck(jwks, issuers, cfg.JWTClockSkew, cliCheck))
	// A token admin-auth minted for a console's federated request is good on the federation
	// listener only (design/48 §6).
	publicAuth := authn.RefuseFederated(auth)
	publicMux := http.NewServeMux()
	registerRoutes(publicMux, routes, reg, publicAuth, generalRL, loginRL, keySets, relay)
	registerEnvironment(publicMux, envs, relay, publicAuth, generalRL, loginRL)
	if err := registerFederation(publicMux, cfg, publicAuth, generalRL); err != nil {
		return nil, err
	}
	out := &muxes{public: publicMux, jwks: jwks}

	if cfg.Federation.ListenAddr != "" {
		member, err := loadFederationMember(cfg)
		if err != nil {
			return nil, err
		}
		// The console's requests share one address, so they get a bucket of their own rather than
		// the per-browser one; the member's own services still limit what they serve.
		fedRL := ratelimit.New(cfg.RateLimitRPS*10, cfg.RateLimitBurst*10)
		fedRL.StartSweeper(ctx, cfg.SweepInterval, cfg.MaxIdleAge)
		inner := http.NewServeMux()
		registerRoutes(inner, routes, reg, auth, fedRL, fedRL, keySets, relay)
		registerEnvironment(inner, envs, relay, auth, fedRL, fedRL)
		out.member, out.memberInner = member, inner
	}
	return out, nil
}

// loadKeySets reads the key sets the route table presents upstream, one entry per
// name a route references. A set whose config is empty is left out, and
// presentRoleKey then refuses those routes: unset means "no caller can use this
// route", never "forward the token anyway", which the upstream would reject with
// a 401 nobody could act on.
func loadKeySets(cfg *config.Config, routes []router.Route) (map[string]*rolekey.Keys, error) {
	sets := map[string]*rolekey.Keys{}
	for _, route := range routes {
		name := route.UpstreamKeySet
		if name == "" {
			continue
		}
		if _, done := sets[name]; done {
			continue
		}
		switch name {
		case router.KeySetOpsAdmin:
			if len(cfg.OpsAdminKeyPaths) == 0 {
				slog.Warn("ops admin routes have no key set configured; every call will be refused",
					"key_set", name, "route", route.MuxPattern(),
					"config", "GATEWAY_DEV_OPS_ADMIN_KEY_PATHS")
				continue
			}
			keys, err := rolekey.Load(cfg.OpsAdminKeyPaths)
			if err != nil {
				return nil, fmt.Errorf("key set %s: %w", name, err)
			}
			sets[name] = keys
		default:
			// A route naming a set nothing loads would serve a route with no
			// credential to present, so refuse to start instead.
			return nil, fmt.Errorf("route %s names unknown upstream key set %q", route.MuxPattern(), name)
		}
	}
	return sets, nil
}

// jwksSources maps each authentication domain a route table uses onto its key
// source and expected identity.
//
// This lives in main because it is the one place that already knows both the
// route table and the config, and neither of those should have to know the
// other: `router` stays a pure data package, and `config` stays a list of env
// vars rather than learning what a "staff domain" is.
//
// The switch has a single case on purpose. It keeps the shape identical to
// services/gateway's, so the two entrypoints stay diffable and a future second
// domain is a new case rather than a rewrite. A route in a group with no case
// here reaches verifyIssuers with an empty issuer and stops the process at
// startup, which is the intended failure.
func jwksSources(cfg *config.Config, used map[router.Group]bool) (map[router.Group]string, map[router.Group]authn.Issuer) {
	urls := make(map[router.Group]string, len(used))
	issuers := make(map[router.Group]authn.Issuer, len(used))
	for group := range used {
		switch group {
		case router.GroupStaff:
			urls[group] = cfg.StaffJWKSURL
			issuers[group] = authn.Issuer{Issuer: cfg.StaffIssuer, Audience: cfg.StaffAudience}
		}
	}
	return urls, issuers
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

// verifyClasses asserts every route names a class in the registry (02-ops-gates R26),
// as the player gateway does. Every class here is one no window gates, so this is not
// what keeps the staff plane open; it keeps the vocabulary closed on both edges.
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
func verifyIssuers(routes []router.Route, issuers map[router.Group]authn.Issuer, urls map[router.Group]string) error {
	for _, route := range routes {
		if route.Group == router.GroupPublic {
			continue
		}
		if urls[route.Group] == "" {
			return fmt.Errorf("route %s: group %s has no JWKS URL configured",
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
// Request-time order (outermost first): withGroup -> rateLimit -> auth -> presentRoleKey -> proxy.
// withGroup is outermost so the group is already on the request info by the
// time the limiter or auth rejects, which is what labels a rejection's metric
// and log line with the domain it was rejected for. The limiter runs before
// auth so a flood of bad tokens is turned away before any signature check.
// presentRoleKey sits inside auth because it needs the verified claims: it is
// what replaces the caller's token with an upstream's own credential.
func registerRoutes(mux *http.ServeMux, routes []router.Route, reg *proxy.Registry, auth authn.Middleware, generalRL, loginRL *ratelimit.Limiter, keySets map[string]*rolekey.Keys, relay *envrelay.Relay) {
	for _, route := range routes {
		var proxied http.Handler = reg.HandlerFor(route)
		if route.UpstreamKeySet != "" {
			proxied = presentRoleKey(route, keySets[route.UpstreamKeySet], proxied)
		}
		handler := auth(route, proxied)
		// /admin/ is unlimited: one page load fetches dozens of hashed assets,
		// and a per-IP bucket there breaks the UI rather than stopping abuse.
		if !unlimitedPatterns[route.Pattern] {
			rl := generalRL
			if loginPatterns[route.Pattern] {
				rl = loginRL
			}
			handler = rl.Wrap(handler)
		}
		if route.ForwardCookies {
			// The refresh cookies of other environments' sessions are not this admin-auth's.
			handler = envrelay.StripEnvironmentCookies(handler)
		}
		handler = withGroup(route.Group, relay.GuardLoops(handler))
		mux.Handle(route.MuxPattern(), handler)
	}

	// Catch-all: ServeMux has no NotFoundHandler, so "/" at lowest specificity
	// ensures unmatched paths return COM-5 JSON instead of plain text. It stays
	// unlimited: a 404 costs nothing and limiting it would just map the surface.
	mux.Handle("/", withGroup(router.GroupPublic, relay.GuardLoops(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apierr.WriteError(w, r, http.StatusNotFound, "not_found", "the requested path does not exist")
	}))))
}

func withGroup(g router.Group, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obslog.SetGroup(r.Context(), g.String())
		next.ServeHTTP(w, r)
	})
}

// Actor headers ops reads so the audit trail names the person, not the key. They
// are trusted there only as far as the key that carried them
// (services/ops/internal/api/maintenance.go), and this edge is the only holder
// of that key, which is what makes setting them here meaningful.
const actorIDHeader = "X-Otomo-Actor-Id"

// presentRoleKey replaces the caller's staff token with the key for the role the
// token proved, for routes whose upstream authenticates by key rather than by
// token.
//
// ops's admin API is that upstream: it admits one static key per staff role
// (viewer, live_ops, admin) and its own comment says the holder is "whatever sits
// between the console and this service". The browser never holds one, so this is
// the only place the exchange can happen. The caller's own role is what decides
// which key goes on the wire - never a fixed higher one - so ops's role check
// keeps doing the same work it did before this route existed, and a viewer who
// somehow got past the edge still meets a viewer key.
//
// The alternative was to forward the staff token, which ops cannot read: it
// decodes the header as a base64url key and answers 401 to anything else, so the
// screen would be wired and unusable.
//
// TODO(design/25-ops-gates.md G7): the decision has the admin API verify staff
// tokens itself. When that lands this wrapper and GATEWAY_DEV_OPS_ADMIN_KEY_PATHS
// go away and the token is forwarded; the actor headers stay either way.
func presentRoleKey(route router.Route, keys *rolekey.Keys, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := authn.ClaimsFrom(r.Context())
		if claims == nil {
			// Unreachable through registerRoutes: auth runs first and refuses a
			// request with no claims. Fail closed anyway rather than proxy a
			// request whose caller this route cannot name.
			apierr.WriteError(w, r, http.StatusUnauthorized, "missing_token", "an access token is required")
			return
		}
		bearer, ok := keys.Bearer(claims.EffectiveRole())
		if !ok {
			// No key set at all, or none for this role: a deployment mistake, and
			// one the caller cannot fix. Say so and do not proxy.
			slog.Error("upstream key set cannot serve this caller",
				"route", route.MuxPattern(), "key_set", route.UpstreamKeySet,
				"role", claims.EffectiveRole().String())
			apierr.WriteError(w, r, http.StatusServiceUnavailable, "unavailable",
				"this route has no upstream credential for the caller's role")
			return
		}
		r.Header.Set("Authorization", bearer)
		r.Header.Set(actorIDHeader, claims.Subject)
		next.ServeHTTP(w, r)
	})
}

// loadEnvironments reads the environment registry, or builds the single environment one
// when no file is configured.
func loadEnvironments(cfg *config.Config) (*envrelay.Registry, error) {
	if cfg.EnvironmentsFile == "" {
		return envrelay.Single(cfg.Environment), nil
	}
	// Deprecated by console federation (design/48 §7, docs/reference/compatibility.md): the SSH relay
	// keeps working, unchanged, for one deprecation window.
	slog.Warn("GATEWAY_DEV_ENVIRONMENTS_FILE (the SSH environment relay) is deprecated; move to console federation (docs/guide/federate-deployments.md)")
	reg, err := envrelay.Load(cfg.EnvironmentsFile, envrelay.Options{
		LocalKind:  cfg.Environment,
		ListenAddr: cfg.ListenAddr,
	})
	if err != nil {
		return nil, fmt.Errorf("GATEWAY_DEV_ENVIRONMENTS_FILE: %w", err)
	}
	slog.Info("environment registry loaded",
		"self", reg.Self.Name, "kind", reg.Self.Kind, "remotes", len(reg.Remotes))
	return reg, nil
}

// registerEnvironment adds the routes that make this gateway multi-environment aware:
// its own two self-description routes, and, when the registry names remote
// environments, the relay.
//
// The relay routes verify no token here. A remote environment has its own staff
// accounts and signing keys, so a token minted there would not verify against this
// gateway's JWKS and a token minted here would be refused there. What guards the relay
// is the remote gateway_dev, whose route table decides every request; the rate limits
// below only keep one client from using this gateway to hammer it.
func registerEnvironment(mux *http.ServeMux, envs *envrelay.Registry, relay *envrelay.Relay, auth authn.Middleware, generalRL, loginRL *ratelimit.Limiter) {
	prober := envrelay.NewProber(envs, relay)
	for _, route := range router.LocalRoutes() {
		var h http.Handler
		switch route.Pattern {
		case router.SelfEnvPattern:
			h = envrelay.SelfHandler(envs)
		case router.SelfEnvironmentsPattern:
			h = prober.EnvironmentsHandler()
		default:
			panic("gateway_dev: local route without a handler: " + route.Pattern)
		}
		h = generalRL.Wrap(auth(route, h))
		mux.Handle(route.MuxPattern(), withGroup(route.Group, relay.GuardLoops(h)))
	}

	if len(envs.Remotes) == 0 {
		return
	}
	relayed := relay.Handler()
	mux.Handle(router.RelayAdminAuthPattern, withGroup(router.GroupPublic, relay.GuardLoops(loginRL.Wrap(relayed))))
	mux.Handle(router.RelayAdminAPIPattern, withGroup(router.GroupPublic, relay.GuardLoops(generalRL.Wrap(relayed))))
}
