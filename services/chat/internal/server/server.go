// Package server builds and runs chat's two HTTP listeners.
//
// The internal listener is the adapters' and takes a D4 service key. A game client reaches chat
// only through the optional player listener below, behind the gateway, with its own access token.
//
//	:8081  the API (CHAT_INTERNAL_ADDR), every route behind chat_adapter.key
//	:8080  the player API (CHAT_PLAYER_ADDR), off unless set, every route behind a player token
//	:9090  health, readiness, metrics and pprof (CHAT_METRICS_ADDR), never routed to and with
//	       no authentication of its own, because not being routed is the whole access control
//
// They start together and shut down together against one deadline, so a SIGTERM cannot leave
// one draining while another has closed.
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

	"github.com/otomo-live/otomo/services/chat/internal/api"
	"github.com/otomo-live/otomo/services/chat/internal/chat"
	"github.com/otomo-live/otomo/services/chat/internal/config"
	"github.com/otomo-live/otomo/services/chat/internal/playerapi"
	"github.com/otomo-live/otomo/services/chat/internal/servicekey"
	"github.com/otomo-live/otomo/services/gatepolicy"
)

// readHeaderTimeout bounds how long a client may take to send request headers: the slowloris
// guard, deliberately much shorter than the read budget a real handler gets.
const readHeaderTimeout = 5 * time.Second

// Deps is everything the server needs from outside. Only Logger has a fallback, so the zero
// value starts a server that reports itself unready — which is what lets a test run one with
// no database.
type Deps struct {
	// Chat is the domain. Nil is a server whose routes answer 500 rather than one that
	// panics: a route assembled without the thing behind it is a programming error, not a
	// client's.
	Chat *chat.Service
	// Keys are the D4 keys the listener accepts. Nil accepts nobody.
	Keys *servicekey.Keys
	// Subjects backs the subject routes (export and erase one player, design/41). Nil answers
	// them 500; without chat_session.key in Keys they refuse every caller first.
	Subjects api.SubjectStore
	// Player is the player-facing API; nil, or an empty CHAT_PLAYER_ADDR, runs no player
	// listener.
	Player *playerapi.API
	// Ready is the readiness probe main composes from Postgres and the rules document.
	Ready func(ctx context.Context) error
	// Extra are collectors other packages own, registered so /metrics is one registry.
	Extra   []prometheus.Collector
	Version string
	Logger  *slog.Logger
}

// internalRoute is one route on the API listener: its pattern, the roles admitted on it, and the
// handler behind it. The class is stated in the row too, which is what CheckClasses reads: a
// route cannot be registered without a class (02-ops-gates R26).
type internalRoute struct {
	Pattern string
	Roles   []servicekey.Role
	Handler http.HandlerFunc
	Class   gatepolicy.Class
}

// Server owns the two listeners and the metrics registry behind them.
type Server struct {
	cfg     config.Config
	deps    Deps
	log     *slog.Logger
	metrics *metrics
	ready   atomic.Bool

	started     chan struct{}
	mu          sync.Mutex
	apiAddr     net.Addr
	playerAddr  net.Addr
	metricsAddr net.Addr
}

// New returns a Server with its metrics registry already built. The ready flag starts false.
func New(cfg config.Config, deps Deps) *Server {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	extra := make([]prometheus.Collector, 0, len(deps.Extra))
	for _, c := range deps.Extra {
		extra = append(extra, c)
	}
	return &Server{
		cfg:     cfg,
		deps:    deps,
		log:     log,
		metrics: newMetrics(deps.Version, extra),
		started: make(chan struct{}),
	}
}

// SetReady flips the flag /readyz consults. Call it once every start-up dependency has been
// verified; never before Run, or the service reports ready while nothing is listening.
func (s *Server) SetReady(ready bool) { s.ready.Store(ready) }

// Started is closed once both listeners are bound.
func (s *Server) Started() <-chan struct{} { return s.started }

// APIAddr is the address the API listener is bound to, meaningful once Started is closed. Port 0
// in the configuration is how a test gets a free port.
func (s *Server) APIAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.apiAddr
}

// PlayerAddr is the address of the player listener, or nil when there is none.
func (s *Server) PlayerAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.playerAddr
}

// MetricsAddr is the address of the health, metrics and pprof listener.
func (s *Server) MetricsAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metricsAddr
}

// Run binds both listeners and serves until ctx is cancelled, then shuts them down within
// cfg.ShutdownTimeout.
func (s *Server) Run(ctx context.Context) error {
	apiLn, err := net.Listen("tcp", s.cfg.InternalAddr)
	if err != nil {
		return fmt.Errorf("listen on CHAT_INTERNAL_ADDR %q: %w", s.cfg.InternalAddr, err)
	}
	metricsLn, err := net.Listen("tcp", s.cfg.MetricsAddr)
	if err != nil {
		_ = apiLn.Close()
		return fmt.Errorf("listen on CHAT_METRICS_ADDR %q: %w", s.cfg.MetricsAddr, err)
	}
	var playerLn net.Listener
	if s.playerEnabled() {
		playerLn, err = net.Listen("tcp", s.cfg.Player.Addr)
		if err != nil {
			_ = apiLn.Close()
			_ = metricsLn.Close()
			return fmt.Errorf("listen on CHAT_PLAYER_ADDR %q: %w", s.cfg.Player.Addr, err)
		}
	}

	apiSrv := &http.Server{
		Handler:           s.apiHandler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       s.cfg.ReadTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	metricsSrv := &http.Server{
		Handler:           s.metricsHandler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       s.cfg.ReadTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}

	// The player listener carries the long poll, which outlives WriteTimeout by design, so no
	// WriteTimeout is set on this one. The handler bounds each request itself (wait is at most
	// 25 s) and the request's own context ends it when the client goes. Slowloris is still
	// bounded by the header and read timeouts.
	var playerSrv *http.Server
	if playerLn != nil {
		playerSrv = &http.Server{
			Handler:           s.playerHandler(),
			ReadHeaderTimeout: readHeaderTimeout,
			ReadTimeout:       s.cfg.ReadTimeout,
			IdleTimeout:       s.cfg.IdleTimeout,
			ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		}
	}

	s.mu.Lock()
	s.apiAddr, s.metricsAddr = apiLn.Addr(), metricsLn.Addr()
	if playerLn != nil {
		s.playerAddr = playerLn.Addr()
	}
	s.mu.Unlock()
	close(s.started)

	g, groupCtx := errgroup.WithContext(ctx)

	g.Go(func() error {
		<-groupCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
		defer cancel()
		s.log.Info("shutting down", slog.Duration("timeout", s.cfg.ShutdownTimeout))
		errs := make(chan error, 3)
		n := 2
		go func() { errs <- apiSrv.Shutdown(shutdownCtx) }()
		go func() { errs <- metricsSrv.Shutdown(shutdownCtx) }()
		if playerSrv != nil {
			n++
			go func() { errs <- playerSrv.Shutdown(shutdownCtx) }()
		}
		var all []error
		for i := 0; i < n; i++ {
			all = append(all, <-errs)
		}
		return errors.Join(all...)
	})
	if playerSrv != nil {
		g.Go(func() error {
			if err := playerSrv.Serve(playerLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("player listener: %w", err)
			}
			return nil
		})
	}
	g.Go(func() error {
		if err := apiSrv.Serve(apiLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("api listener: %w", err)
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

// specs is the API listener's table without handlers: every route chat serves, the roles
// admitted on it, and its class. CheckClasses reads this, so a route cannot be classified
// differently from the way it is registered.
func specs() []internalRoute {
	adapter := []servicekey.Role{servicekey.RoleAdapter}
	return []internalRoute{
		// Resolve: an adapter opens (or re-opens) the channel for a party, a match or the
		// instance's global channel.
		{Pattern: api.ResolveChannelPattern, Roles: adapter, Class: gatepolicy.ClassInternal},
		// Read: the adapter's cursor loop.
		{Pattern: api.ReadMessagesPattern, Roles: adapter, Class: gatepolicy.ClassInternal},
		// Write: one message, idempotent on the caller's key.
		{Pattern: api.SendMessagePattern, Roles: adapter, Class: gatepolicy.ClassInternal},
		// Player data rights (design/41): Session's privacy orchestrator exports or erases one
		// player's messages, with chat_session.key. No adapter key reaches them.
		{Pattern: api.SubjectExportPattern, Roles: []servicekey.Role{servicekey.RoleSession}, Class: gatepolicy.ClassInternal},
		{Pattern: api.SubjectErasePattern, Roles: []servicekey.Role{servicekey.RoleSession}, Class: gatepolicy.ClassInternal},
	}
}

// routes is specs with the handlers attached, which is what the mux registers.
func (s *Server) routes() []internalRoute {
	handlers := map[string]http.HandlerFunc{
		api.ResolveChannelPattern: api.ResolveChannel(s.deps.Chat),
		api.ReadMessagesPattern:   api.ReadMessages(s.deps.Chat),
		api.SendMessagePattern:    api.SendMessage(s.deps.Chat),
		api.SubjectExportPattern:  api.SubjectExport(s.deps.Subjects),
		api.SubjectErasePattern:   api.SubjectErase(s.deps.Subjects),
	}
	out := specs()
	for i := range out {
		out[i].Handler = handlers[out[i].Pattern]
	}
	return out
}

// apiHandler assembles the API mux. Every real route is guarded by the key row it was registered
// with. The catch-all is not, which is the same choice Session and Patch make on their internal
// listeners: a 401 for an unknown path would tell an unauthenticated caller which paths exist.
func (s *Server) apiHandler() http.Handler {
	mux := http.NewServeMux()
	for _, rt := range s.routes() {
		mux.Handle(rt.Pattern, s.guard(rt.Roles, rt.Handler))
	}
	mux.Handle("/", http.HandlerFunc(api.NotFound))

	var h http.Handler = mux
	h = s.withRecover(h)
	h = s.metrics.middleware(h)
	h = s.withAccessLog(h)
	h = withRequestID(h)
	return h
}

// playerEnabled reports whether the player listener runs: an address, and the API behind it.
func (s *Server) playerEnabled() bool { return s.cfg.Player.Addr != "" && s.deps.Player != nil }

// playerSpec is one route of the player listener with the class the gateway binds it under.
type playerSpec struct {
	Pattern string
	Class   gatepolicy.Class
}

// playerSpecs is the player listener's table without handlers. The classes are Session's: a read
// is a session.read and a send or a typing update a session.write, so a maintenance window that
// stops player writes stops sending and a read-only one still lets a party read its channel.
func playerSpecs() []playerSpec {
	return []playerSpec{
		{playerapi.ReadPattern, gatepolicy.ClassSessionRead},
		{playerapi.SendPattern, gatepolicy.ClassSessionWrite},
		{playerapi.TypingPattern, gatepolicy.ClassSessionWrite},
		{playerapi.SettingsGetPattern, gatepolicy.ClassSessionRead},
		{playerapi.SettingsPutPattern, gatepolicy.ClassSessionWrite},
	}
}

// playerHandler assembles the player mux. Every route is behind the token check inside the API's
// own handlers; the catch-all answers 404 without one, as the internal mux's does.
func (s *Server) playerHandler() http.Handler {
	mux := http.NewServeMux()
	for _, rt := range s.deps.Player.Routes() {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	mux.Handle("/", http.HandlerFunc(api.NotFound))

	var h http.Handler = mux
	h = s.withRecover(h)
	h = s.metrics.middleware(h)
	h = s.withAccessLog(h)
	h = withRequestID(h)
	return h
}

// guard admits a request only when it presents a key for one of roles.
func (s *Server) guard(roles []servicekey.Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, status := s.deps.Keys.Authorize(r.Header.Get("Authorization"), roles...)
		switch status {
		case 0:
			next.ServeHTTP(w, r)
		case http.StatusForbidden:
			api.WriteError(w, r, status, "forbidden", "this key may not call chat")
		default:
			api.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "a service key is required")
		}
	})
}

// metricsHandler assembles the internal mux: health, readiness, Prometheus metrics and pprof,
// with no authentication and no access logging. Nothing is routed to this port and the image
// publishes none, which is the whole access-control story.
func (s *Server) metricsHandler() http.Handler {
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

// readiness reports whether chat can serve traffic: the start-up flag, then the injected probe.
// The probe is cheap by construction — a cached Postgres ping and an in-memory pointer — because
// a load balancer may call this every second.
func (s *Server) readiness(ctx context.Context) error {
	if !s.ready.Load() {
		return errors.New("service is still starting up")
	}
	if s.deps.Ready != nil {
		return s.deps.Ready(ctx)
	}
	return nil
}
