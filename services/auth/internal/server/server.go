// Package server builds and runs the service's two HTTP listeners.
//
// The public listener carries the API. The internal listener carries /healthz,
// /readyz, /metrics and pprof, and is never routed to from outside the Docker
// network — it has no authentication of its own, so that isolation is the only thing
// keeping it private. Both listeners start together and shut down together against a
// single deadline, so a SIGTERM cannot leave one draining while the other has already
// closed.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sync/errgroup"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/servicekey"
	"github.com/otomo-live/otomo/services/auth/internal/sharedlimit"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/token"
	"github.com/otomo-live/otomo/services/gatepolicy"
)

// readHeaderTimeout bounds how long a client may take to send request headers. It is
// deliberately not configurable and deliberately much shorter than cfg.ReadTimeout:
// it is the slowloris guard, and a per-request read budget generous enough to be
// useful to real handlers is far too generous to also serve as one.
const readHeaderTimeout = 5 * time.Second

// bearerLeeway is the clock skew the account-scoped routes allow on a player token's
// time claims: GATEWAY_JWT_CLOCK_SKEW's and SESSION_JWT_CLOCK_SKEW's default, so Auth
// accepts exactly what the gateway in front of it accepted (01-auth §6).
const bearerLeeway = 30 * time.Second

// Deps is everything the server needs from the outside. Only Logger has a fallback
// (slog.Default), and every field is optional, so the zero value starts a usable
// server — which is what lets the tests run one with no dependencies at all. No field
// may be nil-checked at call time; the constructors here are the only checking.
type Deps struct {
	JWKS     api.JWKSProvider
	Signer   *token.Signer
	Logins   api.LoginStore
	Refresh  api.RefreshStore
	Sessions api.SessionStore
	Accounts api.AccountEraser
	// Identities backs GET, POST and DELETE /auth/identities (design/21 §5).
	Identities api.IdentityStore
	// SignIns counts sign-ins for Session's experiment metrics on the internal API
	// (design/37 §11.2). Nil leaves that route at 501.
	SignIns api.SignInCounter
	// Subjects backs the internal export and erasure of one player (design/41). Nil leaves
	// those routes at 501.
	Subjects api.SubjectStore
	// Steam is the Steam provider (design/21 §3.1). Nil, or one not configured, answers
	// its routes 503 provider_not_configured.
	Steam *identity.Steam
	// Google is the Google provider and OAuth the generic OAuth 2.0 / OIDC providers
	// (design/21 §3.2; docs/guide/sign-in-providers.md). Nil or unconfigured answers
	// 503 provider_not_configured.
	Google *identity.OAuth
	OAuth  []*identity.OAuth
	// Apple is Sign in with Apple. Nil or unconfigured answers 503 provider_not_configured.
	Apple        *identity.Apple
	Pepper       *pepper.Pepper
	Ready        func(ctx context.Context) error
	Version      string
	JWKSKeyCount int
	Logger       *slog.Logger
	// Gate holds ops's snapshot and answers for a request. Nil, or one that
	// has never held a snapshot, is unarmed: every request passes.
	Gate Gate
	// Collectors are extra metrics to export on /metrics.
	Collectors []prometheus.Collector
	// ServiceKeys admits the internal API's callers (design/21 §9). With it and
	// cfg.InternalAddr both set, Run starts the internal API listener; with either missing,
	// it starts none, and Session's staff page shows linked accounts as unavailable.
	ServiceKeys *servicekey.Keys
	// ProviderLimit, when set, keeps the provider routes' per-address buckets in Valkey
	// (AUTH_VALKEY_URL), shared by every copy. Nil keeps them in-process.
	ProviderLimit *sharedlimit.Shared
}

// Server owns the two listeners and the metrics registry behind them. Build it with
// New and run it with Run; the addresses are only meaningful between Started closing
// and Run returning.
type Server struct {
	cfg     config.Config
	deps    Deps
	log     *slog.Logger
	metrics *metrics
	ready   atomic.Bool

	started     chan struct{}
	mu          sync.Mutex
	publicAddr  net.Addr
	metricsAddr net.Addr
	internalAPI net.Addr // nil when the internal API listener is off
}

// New returns a Server with its metrics registry already built and populated. The
// ready flag starts false, so /readyz answers 503 until the caller has finished its
// own startup checks and calls SetReady(true).
func New(cfg config.Config, deps Deps) *Server {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	m := newMetrics(deps.Version, deps.JWKSKeyCount, deps.Collectors...)
	deps.Steam.SetObserver(m)
	if deps.Google == nil {
		// An unconfigured Google, so its routes answer 503 instead of dereferencing nil.
		deps.Google = identity.NewGoogle("", "", "", "", time.Second, nil, log)
	}
	deps.Google.SetObserver(m)
	if deps.Apple == nil {
		deps.Apple = identity.NewApple(identity.AppleSettings{}, nil, log)
	}
	deps.Apple.SetObserver(m)
	for _, o := range deps.OAuth {
		o.SetObserver(m)
		m.registerProvider(o.Method())
	}
	return &Server{
		cfg:     cfg,
		deps:    deps,
		log:     log,
		metrics: m,
		started: make(chan struct{}),
	}
}

// SetJWKSKeyCount publishes the number of keys in a rebuilt JWKS as
// auth_jwks_keys_active.
func (s *Server) SetJWKSKeyCount(n int) {
	s.metrics.SetJWKSKeys(n)
}

// SetReady flips the flag /readyz consults. Call it once every startup dependency
// has been verified; never call it before Run, or the service will report ready
// while nothing is listening.
func (s *Server) SetReady(ready bool) {
	s.ready.Store(ready)
}

// Started returns a channel that is closed once both listeners are bound and their
// addresses are recorded. Tests wait on it instead of polling or sleeping, which is
// what keeps them from being flaky on a slow machine.
func (s *Server) Started() <-chan struct{} {
	return s.started
}

// PublicAddr returns the address the public listener is bound to. It is the
// configured address except when that asked for port 0, which is how a test gets a
// free port; the result is only meaningful once Started is closed.
func (s *Server) PublicAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publicAddr
}

// MetricsAddr returns the address the internal listener is bound to, with the same
// port-0 caveat as PublicAddr.
func (s *Server) MetricsAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metricsAddr
}

// InternalAPIAddr returns the address of the internal API listener, or nil when it is off
// (design/21 §9), with the same port-0 caveat as PublicAddr.
func (s *Server) InternalAPIAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.internalAPI
}

// internalAPIOn reports whether Run starts the internal API listener.
func (s *Server) internalAPIOn() bool {
	return s.cfg.InternalAddr != "" && s.deps.ServiceKeys != nil
}

// internalRoutes is the internal API's route table. Every row is class internal: never
// gated, never routed to by a gateway, admitted by a service key alone.
func internalRoutes() []api.Route {
	return []api.Route{
		{Method: http.MethodGet, Path: "/internal/auth/accounts/{account_id}/identities", Class: gatepolicy.ClassInternal},
		{Method: http.MethodPost, Path: "/internal/auth/experiment-facts/logins", Class: gatepolicy.ClassInternal},
		// Session's privacy orchestrator (design/41): export and erase one player.
		{Method: http.MethodGet, Path: "/internal/auth/subjects/{player_id}", Class: gatepolicy.ClassInternal},
		{Method: http.MethodDelete, Path: "/internal/auth/subjects/{player_id}", Class: gatepolicy.ClassInternal},
	}
}

// internalAPIHandler assembles the internal API: each route behind its one service key,
// inside the same request ID, access log and recovery the public routes have.
func (s *Server) internalAPIHandler() http.Handler {
	routes := internalRoutes()
	handlers := map[string]http.Handler{}
	if s.deps.Identities != nil {
		handlers["GET /internal/auth/accounts/{account_id}/identities"] = s.deps.ServiceKeys.Require(
			servicekey.RoleSession, api.AccountIdentities(s.deps.Identities, s.log))
	}
	if s.deps.Subjects != nil && s.deps.Pepper != nil {
		handlers["GET /internal/auth/subjects/{player_id}"] = s.deps.ServiceKeys.Require(
			servicekey.RoleSession, api.SubjectExport(s.deps.Subjects, s.log))
		handlers["DELETE /internal/auth/subjects/{player_id}"] = s.deps.ServiceKeys.Require(
			servicekey.RoleSession, api.SubjectErase(s.deps.Subjects, s.deps.Pepper, s.log))
	}
	if s.deps.SignIns != nil {
		handlers["POST /internal/auth/experiment-facts/logins"] = s.deps.ServiceKeys.Require(
			servicekey.RoleSession, api.LoginFacts(s.deps.SignIns, s.log))
	}
	mux := http.NewServeMux()
	for _, rt := range routes {
		h, ok := handlers[rt.Method+" "+rt.Path]
		if !ok {
			h = http.HandlerFunc(api.NotImplemented)
		}
		mux.Handle(rt.Method+" "+rt.Path, h)
	}
	mux.Handle("/", api.NotFoundOrMethodNotAllowed(routes))

	var h http.Handler = mux
	h = s.withRecover(h)
	h = s.withAccessLog(h)
	h = withRequestID(h)
	return h
}

// Run binds both listeners and serves until ctx is cancelled, then shuts them down
// gracefully within cfg.ShutdownTimeout and returns.
//
// Binding happens before the goroutines start, so a port already in use is reported
// as a plain error rather than a listener that dies asynchronously. Cancelling ctx
// stops accepting new connections but lets in-flight requests finish, which is what
// makes a rolling deploy drop no requests.
func (s *Server) Run(ctx context.Context) error {
	publicLn, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on AUTH_LISTEN_ADDR %q: %w", s.cfg.ListenAddr, err)
	}
	metricsLn, err := net.Listen("tcp", s.cfg.MetricsAddr)
	if err != nil {
		_ = publicLn.Close()
		return fmt.Errorf("listen on AUTH_METRICS_ADDR %q: %w", s.cfg.MetricsAddr, err)
	}
	// The internal API listener (design/21 §9), bound up front like the other two so a port
	// in use is a plain start-up error.
	var internalLn net.Listener
	if s.internalAPIOn() {
		internalLn, err = net.Listen("tcp", s.cfg.InternalAddr)
		if err != nil {
			_ = publicLn.Close()
			_ = metricsLn.Close()
			return fmt.Errorf("listen on AUTH_INTERNAL_ADDR %q: %w", s.cfg.InternalAddr, err)
		}
	}

	publicSrv := &http.Server{
		Handler:           s.publicHandler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       s.cfg.ReadTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	metricsSrv := &http.Server{
		Handler:           s.internalHandler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       s.cfg.ReadTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}

	servers := []*http.Server{publicSrv, metricsSrv}
	var internalSrv *http.Server
	if internalLn != nil {
		internalSrv = &http.Server{
			Handler:           s.internalAPIHandler(),
			ReadHeaderTimeout: readHeaderTimeout,
			ReadTimeout:       s.cfg.ReadTimeout,
			WriteTimeout:      s.cfg.WriteTimeout,
			IdleTimeout:       s.cfg.IdleTimeout,
			ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		}
		servers = append(servers, internalSrv)
	}

	s.mu.Lock()
	s.publicAddr = publicLn.Addr()
	s.metricsAddr = metricsLn.Addr()
	if internalLn != nil {
		s.internalAPI = internalLn.Addr()
	}
	s.mu.Unlock()
	close(s.started)

	g, groupCtx := errgroup.WithContext(ctx)

	g.Go(func() error {
		<-groupCtx.Done()

		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
		defer cancel()

		s.log.Info("shutting down", slog.Duration("timeout", s.cfg.ShutdownTimeout))

		// Every listener shuts down against one shared deadline, so none waits out
		// another's in-flight requests.
		errs := make(chan error, len(servers))
		for _, srv := range servers {
			go func() { errs <- srv.Shutdown(shutdownCtx) }()
		}
		var all []error
		for range servers {
			all = append(all, <-errs)
		}
		return errors.Join(all...)
	})
	if internalSrv != nil {
		g.Go(func() error {
			if err := internalSrv.Serve(internalLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("internal API listener: %w", err)
			}
			return nil
		})
	}
	g.Go(func() error {
		if err := publicSrv.Serve(publicLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("public listener: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		if err := metricsSrv.Serve(metricsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("metrics listener: %w", err)
		}
		return nil
	})

	return g.Wait()
}

// publicRoutes is this server's route table, as its configuration has it.
func (s *Server) publicRoutes() []api.Route { return publicRoutes(s.cfg.PrototypeEnabled) }

// CheckClasses is R26 for this service: every route, the prototype login included, names
// a class in the registry. auth.go runs it before it opens anything, so a route nobody
// classified is a failed start rather than a route every window leaves open.
func CheckClasses() error { return checkClasses(append(publicRoutes(true), internalRoutes()...)) }

func checkClasses(routes []api.Route) error {
	for _, rt := range routes {
		if err := gatepolicy.CheckRoute(rt.Method+" "+rt.Path, rt.Class); err != nil {
			return err
		}
	}
	return nil
}

// publicRoutes is this service's route table, each route with its class in the ops gates'
// registry (02-ops-gates §9, R26). A class says what a route is; publicHandler says which
// routes run the gate. JWKS runs none: services fetch it, not clients, and they send no
// client version.
func publicRoutes(prototype bool) []api.Route {
	routes := []api.Route{
		{Method: http.MethodGet, Path: "/.well-known/jwks.json", Class: gatepolicy.ClassAuthRefresh},
		{Method: http.MethodPost, Path: "/auth/anonymous", Class: gatepolicy.ClassAuthLogin},
		{Method: http.MethodPost, Path: "/auth/refresh", Class: gatepolicy.ClassAuthRefresh},
		{Method: http.MethodPost, Path: "/auth/logout", Class: gatepolicy.ClassAuthRefresh},
		{Method: http.MethodGet, Path: "/auth/sessions", Class: gatepolicy.ClassAuthRefresh},
		{Method: http.MethodDelete, Path: "/auth/sessions", Class: gatepolicy.ClassAuthRefresh},
		{Method: http.MethodDelete, Path: "/auth/sessions/{family_id}", Class: gatepolicy.ClassAuthRefresh},
		{Method: http.MethodDelete, Path: "/auth/account", Class: gatepolicy.ClassSessionWrite},
		// design/21 §10. Sign-in and link are auth.login: they present a credential and
		// add a way in, so block_login stops them. Listing is a read, like the session
		// list. Unlink is session.write, like erasure: a destructive write to the account
		// that presents no credential, so it closes with the service.
		{Method: http.MethodPost, Path: "/auth/steam", Class: gatepolicy.ClassAuthLogin},
		{Method: http.MethodGet, Path: "/auth/identities", Class: gatepolicy.ClassAuthRefresh},
		{Method: http.MethodPost, Path: "/auth/identities/steam", Class: gatepolicy.ClassAuthLogin},
		{Method: http.MethodDelete, Path: "/auth/identities/{method}", Class: gatepolicy.ClassSessionWrite},
		// Google, and the generic OAuth 2.0 / OIDC providers under one wildcard: the same
		// classes as Steam, whichever provider it is.
		{Method: http.MethodPost, Path: "/auth/google", Class: gatepolicy.ClassAuthLogin},
		{Method: http.MethodPost, Path: "/auth/identities/google", Class: gatepolicy.ClassAuthLogin},
		{Method: http.MethodPost, Path: "/auth/oauth/{provider}", Class: gatepolicy.ClassAuthLogin},
		{Method: http.MethodPost, Path: "/auth/identities/oauth/{provider}", Class: gatepolicy.ClassAuthLogin},
		// Sign in with Apple: the same classes as Steam and Google.
		{Method: http.MethodPost, Path: "/auth/apple", Class: gatepolicy.ClassAuthLogin},
		{Method: http.MethodPost, Path: "/auth/identities/apple", Class: gatepolicy.ClassAuthLogin},
		// The sign-in methods this deployment offers: a read anyone may make, before signing in.
		{Method: http.MethodGet, Path: "/auth/providers", Class: gatepolicy.ClassAuthRefresh},
	}
	// The prototype provider (01-auth §11.7): registered only when enabled, which config
	// allows only with AUTH_ENV=dev, so on every real deployment the path is a 404.
	if prototype {
		routes = append(routes, api.Route{Method: http.MethodPost, Path: "/auth/prototype", Class: gatepolicy.ClassAuthLogin})
	}
	return routes
}

// publicHandler assembles the public mux and its middleware chain.
//
// Middleware is wrapped innermost-first, so a request passes through the client
// address, request ID, then the access log, then metrics, then panic recovery, and
// finally the router. The order is load-bearing: the client address comes first so
// nothing below sees an X-Forwarded-For it might trust; request ID has to come before
// the recovery handler so it can put the ID in a 500 body; and recovery has to be inside
// the log and metrics so a panicking request is still counted and logged with its real
// status.
func (s *Server) publicHandler() http.Handler {
	routes := s.publicRoutes()

	// Keyed by method and path, as the mux registers them.
	handlers := map[string]http.Handler{
		"GET /.well-known/jwks.json": api.JWKS(s.deps.JWKS),
	}
	// One limiter for every provider route: the budget is the address's, whichever
	// provider or route it spends it on (design/21 §7).
	limiter := api.NewProviderLimiter(s.cfg.ProviderRatePerMinute, s.cfg.ProviderRateBurst)
	if s.deps.ProviderLimit != nil {
		limiter.Share(s.deps.ProviderLimit)
	}
	// A server built without its stores, signer or pepper (the tests' zero-value
	// Deps) keeps answering 501 on the /auth/* routes rather than panicking on a nil
	// dependency. auth.go always supplies all of them.
	if s.deps.Logins != nil && s.deps.Signer != nil && s.deps.Pepper != nil {
		login := api.AnonymousDeps{
			Logins:       s.deps.Logins,
			Pepper:       s.deps.Pepper,
			LegacyLookup: s.cfg.DeviceLegacyLookup,
			Issuer:       s.deps.Signer,
			AccessTTL:    s.deps.Signer.TTL,
			RefreshTTL:   s.cfg.RefreshTokenTTL,
			Outcomes:     s.metrics,
			Logger:       s.log,

			CreateQuotaPerHour: s.cfg.CreateQuotaPerIPHour,
		}
		handlers["POST /auth/anonymous"] = s.gate(gatepolicy.ClassAuthLogin, api.Anonymous(login))
		// The same login, with the one difference: which provider it calls.
		handlers["POST /auth/prototype"] = s.gate(gatepolicy.ClassAuthLogin, api.Login(login, identity.Fixture{}))

		// The external providers: the same login again, behind the per-address limit,
		// which runs after the gate so a blocked build spends no provider budget.
		steam := login
		steam.Checks = s.metrics
		handlers["POST /auth/steam"] = s.gate(gatepolicy.ClassAuthLogin,
			api.LimitProvider(limiter, s.deps.Pepper, identity.MethodSteam, s.metrics, api.Login(steam, s.deps.Steam)))
		handlers["POST /auth/google"] = s.gate(gatepolicy.ClassAuthLogin,
			api.LimitProvider(limiter, s.deps.Pepper, identity.MethodGoogle, s.metrics, api.Login(steam, s.deps.Google)))
		handlers["POST /auth/apple"] = s.gate(gatepolicy.ClassAuthLogin,
			api.LimitProvider(limiter, s.deps.Pepper, identity.MethodApple, s.metrics, api.Login(steam, s.deps.Apple)))
		signIn := map[string]http.Handler{}
		for _, o := range s.deps.OAuth {
			signIn[o.Method()] = api.LimitProvider(limiter, s.deps.Pepper, o.Method(), s.metrics, api.Login(steam, o))
		}
		handlers["POST /auth/oauth/{provider}"] = s.gate(gatepolicy.ClassAuthLogin, api.ByProvider(signIn))
	}
	if s.deps.Refresh != nil && s.deps.Signer != nil {
		handlers["POST /auth/refresh"] = s.gate(gatepolicy.ClassAuthRefresh, api.Refresh(api.RefreshDeps{
			Refresh:    s.deps.Refresh,
			Issuer:     s.deps.Signer,
			AccessTTL:  s.deps.Signer.TTL,
			RefreshTTL: s.cfg.RefreshTokenTTL,
			ReuseGrace: s.cfg.RefreshReuseGrace,
			Outcomes:   s.metrics,
			Logger:     s.log,
		}))
	}
	if s.deps.Refresh != nil {
		handlers["POST /auth/logout"] = api.Logout(api.LogoutDeps{Refresh: s.deps.Refresh, Logger: s.log})
	}
	// The account-scoped routes verify the bearer here, against the same JWKS this
	// server publishes and exports, with the gateway's parser options (01-auth §6).
	verifier := &token.Verifier{
		Keys:     s.deps.JWKS,
		Issuer:   s.cfg.Issuer,
		Audience: s.cfg.Audience,
		Leeway:   bearerLeeway,
	}
	if s.deps.Sessions != nil && s.deps.JWKS != nil {
		deps := api.SessionsDeps{Sessions: s.deps.Sessions, Verifier: verifier, Logger: s.log}
		handlers["GET /auth/sessions"] = api.ListSessions(deps)
		handlers["DELETE /auth/sessions"] = api.RevokeAllSessions(deps)
		handlers["DELETE /auth/sessions/{family_id}"] = api.RevokeSession(deps)
	}
	if s.deps.Identities != nil && s.deps.JWKS != nil && s.deps.Pepper != nil {
		deps := api.IdentitiesDeps{
			Store: s.deps.Identities, Verifier: verifier, Pepper: s.deps.Pepper,
			Changes: s.metrics, Checks: s.metrics, Logger: s.log,
			Known: s.knownMethods(),
		}
		handlers["GET /auth/identities"] = api.ListIdentities(deps)
		handlers["POST /auth/identities/steam"] = s.gate(gatepolicy.ClassAuthLogin,
			api.LimitProvider(limiter, s.deps.Pepper, identity.MethodSteam, s.metrics, api.LinkIdentity(deps, s.deps.Steam)))
		handlers["POST /auth/identities/google"] = s.gate(gatepolicy.ClassAuthLogin,
			api.LimitProvider(limiter, s.deps.Pepper, identity.MethodGoogle, s.metrics, api.LinkIdentity(deps, s.deps.Google)))
		handlers["POST /auth/identities/apple"] = s.gate(gatepolicy.ClassAuthLogin,
			api.LimitProvider(limiter, s.deps.Pepper, identity.MethodApple, s.metrics, api.LinkIdentity(deps, s.deps.Apple)))
		link := map[string]http.Handler{}
		for _, o := range s.deps.OAuth {
			link[o.Method()] = api.LimitProvider(limiter, s.deps.Pepper, o.Method(), s.metrics, api.LinkIdentity(deps, o))
		}
		handlers["POST /auth/identities/oauth/{provider}"] = s.gate(gatepolicy.ClassAuthLogin, api.ByProvider(link))
		handlers["DELETE /auth/identities/{method}"] = s.gate(gatepolicy.ClassSessionWrite, api.UnlinkIdentity(deps))
	}
	if s.deps.Accounts != nil && s.deps.JWKS != nil && s.deps.Pepper != nil {
		handlers["DELETE /auth/account"] = s.gate(gatepolicy.ClassSessionWrite, api.EraseAccount(api.EraseDeps{
			Accounts: s.deps.Accounts, Pepper: s.deps.Pepper, Verifier: verifier, Logger: s.log,
		}))
	}

	handlers["GET /auth/providers"] = api.Providers(s.providerList())

	mux := http.NewServeMux()
	for _, rt := range routes {
		h, ok := handlers[rt.Method+" "+rt.Path]
		if !ok {
			h = http.HandlerFunc(api.NotImplemented)
		}
		mux.Handle(rt.Method+" "+rt.Path, h)
	}
	mux.Handle("/", api.NotFoundOrMethodNotAllowed(routes))

	var h http.Handler = mux
	h = s.withRecover(h)
	h = s.metrics.middleware(h)
	h = s.withAccessLog(h)
	h = withRequestID(h)
	// Outermost, so every layer and handler sees the resolved client address (R25).
	h = withClientAddress(s.cfg.TrustedProxies, h)
	return h
}

// knownMethods are the binding methods this deployment names: the built-in ones and each
// configured generic provider. They are the only values a metric label may take.
func (s *Server) knownMethods() map[string]bool {
	known := map[string]bool{store.MethodDevice: true, identity.MethodSteam: true, identity.MethodGoogle: true, identity.MethodApple: true}
	for _, o := range s.deps.OAuth {
		known[o.Method()] = true
	}
	return known
}

// internalHandler assembles the internal mux: health, readiness, Prometheus metrics
// and pprof, with no authentication and no access logging.
//
// Nothing here is routed through Gateway, and the port is not published in the
// container image. That isolation is the whole access control story — pprof and
// /metrics both leak more than they should if this listener is ever exposed.
func (s *Server) internalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", api.Healthz)
	mux.Handle("GET /readyz", api.Readyz(s.readiness))
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.metrics.registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

// readiness reports whether the service can serve traffic: the startup flag must be
// set, and then the injected dependency check — a Postgres ping — must pass. It is
// called once per /readyz request, so the work behind deps.Ready must be cached;
// store.DB.Ready caches its probe for exactly this reason.
func (s *Server) readiness(ctx context.Context) error {
	if !s.ready.Load() {
		return errors.New("service is still starting up")
	}
	if s.deps.Ready == nil {
		return nil
	}
	return s.deps.Ready(ctx)
}

// providerList is GET /auth/providers: the device login, then every external provider that
// is configured on this deployment, in a fixed order. An unconfigured provider is left out,
// so the list is exactly the set the deployment enabled.
func (s *Server) providerList() []api.ProviderInfo {
	list := []api.ProviderInfo{{
		Method: store.MethodDevice, Label: "Device", Kind: "device",
		SignIn: true, SignInPath: "/auth/anonymous",
	}}
	external := func(method, label, kind, signIn, link string) api.ProviderInfo {
		return api.ProviderInfo{Method: method, Label: label, Kind: kind, SignIn: true, Link: true, SignInPath: signIn, LinkPath: link}
	}
	if s.deps.Steam.Configured() {
		list = append(list, external(identity.MethodSteam, "Steam", "ticket", "/auth/steam", "/auth/identities/steam"))
	}
	if s.deps.Google.Configured() {
		list = append(list, external(identity.MethodGoogle, "Google", "oauth_code", "/auth/google", "/auth/identities/google"))
	}
	if s.deps.Apple.Configured() {
		list = append(list, external(identity.MethodApple, "Apple", "identity_token", "/auth/apple", "/auth/identities/apple"))
	}
	for _, o := range s.deps.OAuth {
		if o.Configured() {
			list = append(list, external(o.Method(), o.Label(), "oauth_code", "/auth/oauth/"+o.Method(), "/auth/identities/oauth/"+o.Method()))
		}
	}
	return list
}
