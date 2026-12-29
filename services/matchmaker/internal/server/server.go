// Package server builds and runs the matchmaker's three listeners (design/19 MM-1).
//
//   - public (MATCHMAKER_LISTEN_ADDR, :8080): the player API from api.PlayerRoutes() — queue a
//     party, read where it stands, cancel it — every route behind a verified player token, so a
//     gateway pointed here by mistake reaches nothing it cannot authorise.
//   - internal (MATCHMAKER_INTERNAL_ADDR, :8081): the internal routes from api.Routes(), each
//     behind its own service-key guard and, before routing, a check that the caller holds a key
//     this service knows. No gateway routes here and no port is published; player traffic never
//     reaches it.
//   - metrics (MATCHMAKER_METRICS_ADDR, :9090): /healthz, /readyz, /metrics and pprof, with no
//     authentication, so it too stays on otomo-net.
//
// All three start together and shut down together against one deadline.
//
// Routing is generated from api.Routes(), and each route is wrapped with the guard its roles
// name. That is deliberate: adding a route to the table cannot add an unauthenticated one,
// because the only way a handler reaches a listener is through the loop in muxes.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sync/errgroup"

	"github.com/otomo-live/otomo/services/matchmaker/internal/api"
	"github.com/otomo-live/otomo/services/matchmaker/internal/config"
	"github.com/otomo-live/otomo/services/matchmaker/internal/player"
	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
)

// readHeaderTimeout is the slowloris guard, shorter than any read budget a
// handler needs.
const readHeaderTimeout = 5 * time.Second

// Deps is everything the server needs from outside.
type Deps struct {
	// Handlers is one handler per route pattern from api.Routes(). A pattern with no handler is a
	// start-up failure, not a 404: a service that routed a path it never wired would look ready
	// and refuse the one call it exists for.
	Handlers map[string]http.Handler
	// PlayerHandlers is one handler per route pattern from api.PlayerRoutes(), on the public
	// listener. It is a second table rather than one table with a listener column because the two
	// listeners authenticate differently: the internal one by service key and role, the public one
	// by the player token Auth minted.
	PlayerHandlers map[string]http.Handler
	// Player verifies the tokens the public listener accepts. Player routes with no verifier are a
	// start-up failure rather than a listener that admits everyone: the direction of that mistake
	// matters.
	Player *player.Verifier
	// Keys are the D4 service keys. Nil admits nobody, so a server started without them fails
	// closed rather than open.
	Keys *servicekey.Keys
	// Ready is the dependency half of /readyz, called only once SetReady(true).
	Ready func(ctx context.Context) error
	// Collectors are registered beside the server's own metrics.
	Collectors []prometheus.Collector
	Version    string
	Logger     *slog.Logger
}

// Server owns the three listeners and the metrics registry behind them.
type Server struct {
	cfg      config.Config
	deps     Deps
	log      *slog.Logger
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	ready    atomic.Bool

	started                         chan struct{}
	mu                              sync.Mutex
	publicAddr, internal, metricsAd net.Addr
}

// New returns a Server with its registry built. /readyz answers 503 until SetReady.
func New(cfg config.Config, deps Deps) *Server {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	reg := prometheus.NewRegistry()
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "matchmaker_http_requests_total",
		Help: "HTTP requests handled, by listener, route, method and status.",
	}, []string{"listener", "route", "method", "status"})
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "matchmaker_build_info",
		Help: "Build information; the sample value is always 1.",
	}, []string{"version"})
	build.WithLabelValues(deps.Version).Set(1)
	reg.MustRegister(collectors.NewGoCollector(), requests, build)
	for _, c := range deps.Collectors {
		reg.MustRegister(c)
	}
	return &Server{cfg: cfg, deps: deps, log: log, registry: reg, requests: requests, started: make(chan struct{})}
}

// SetReady flips the startup half of /readyz.
func (s *Server) SetReady(ready bool) { s.ready.Store(ready) }

// Started is closed once all three listeners are bound.
func (s *Server) Started() <-chan struct{} { return s.started }

// PublicAddr, InternalAddr and MetricsAddr are the bound addresses, meaningful once
// Started is closed. A test asks for port 0 and reads the real port here.
func (s *Server) PublicAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publicAddr
}

func (s *Server) InternalAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.internal
}

func (s *Server) MetricsAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metricsAd
}

// Run binds the three listeners and serves until ctx is cancelled, then shuts them
// down within cfg.ShutdownTimeout. A port already in use, or a route with no handler, is a
// plain error returned before anything serves.
func (s *Server) Run(ctx context.Context) error {
	public, internal, err := s.muxes()
	if err != nil {
		return err
	}

	addrs := []struct{ name, addr string }{
		{"MATCHMAKER_LISTEN_ADDR", s.cfg.ListenAddr},
		{"MATCHMAKER_INTERNAL_ADDR", s.cfg.InternalAddr},
		{"MATCHMAKER_METRICS_ADDR", s.cfg.MetricsAddr},
	}
	lns := make([]net.Listener, 0, len(addrs))
	for _, a := range addrs {
		ln, err := net.Listen("tcp", a.addr)
		if err != nil {
			for _, l := range lns {
				_ = l.Close()
			}
			return fmt.Errorf("listen on %s %q: %w", a.name, a.addr, err)
		}
		lns = append(lns, ln)
	}

	servers := []*http.Server{
		s.httpServer(s.wrap("public", public)),
		// The listener-wide key check sits outside the router and inside the request-ID and
		// logging middleware: a call with no key, or a key this service does not know, is 401
		// before any path is matched, so an unauthenticated caller cannot map the internal
		// surface.
		s.httpServer(s.wrap("internal", api.RequireKey(s.deps.Keys, internal))),
		s.httpServer(s.metricsHandler()),
	}

	s.mu.Lock()
	s.publicAddr, s.internal, s.metricsAd = lns[0].Addr(), lns[1].Addr(), lns[2].Addr()
	s.mu.Unlock()
	close(s.started)

	g, groupCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		<-groupCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
		defer cancel()
		s.log.Info("shutting down", slog.Duration("timeout", s.cfg.ShutdownTimeout))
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
	for i, srv := range servers {
		g.Go(func() error {
			if err := srv.Serve(lns[i]); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("%s listener: %w", addrs[i].name, err)
			}
			return nil
		})
	}
	return g.Wait()
}

// muxes builds the public and internal routers from the route table, guarding each internal route
// with the roles it names. A route with no handler is an error, and so is a pattern that ServeMux
// refuses — both are things that should stop a deploy rather than 404 in production.
func (s *Server) muxes() (public, internal *http.ServeMux, err error) {
	public = http.NewServeMux()
	internal = http.NewServeMux()
	routes := api.Routes()
	seen := make(map[string]bool, len(routes))

	for _, rt := range routes {
		if seen[rt.Pattern()] {
			return nil, nil, fmt.Errorf("route %q is registered twice", rt.Pattern())
		}
		seen[rt.Pattern()] = true

		handler, ok := s.deps.Handlers[rt.Pattern()]
		if !ok || handler == nil {
			return nil, nil, fmt.Errorf("route %q has no handler", rt.Pattern())
		}
		internal.Handle(rt.Pattern(), s.guardInternal(rt.Roles, handler))
	}
	// The public listener's routes are the player API. A route with no handler, a handler with no
	// route, or player routes with no verifier is a start-up failure: the first two would 404 or
	// dead-code a route nobody notices, and the third would admit everyone.
	for pattern := range s.deps.PlayerHandlers {
		known := false
		for _, rt := range api.PlayerRoutes() {
			if rt.Pattern() == pattern {
				known = true
				break
			}
		}
		if !known {
			return nil, nil, fmt.Errorf("player handler %q has no route", pattern)
		}
	}
	for _, rt := range api.PlayerRoutes() {
		handler, ok := s.deps.PlayerHandlers[rt.Pattern()]
		if !ok || handler == nil {
			return nil, nil, fmt.Errorf("player route %q has no handler", rt.Pattern())
		}
		if s.deps.Player == nil {
			return nil, nil, fmt.Errorf("player route %q has no token verifier", rt.Pattern())
		}
		public.Handle(rt.Pattern(), s.guardPlayer(handler))
	}
	// An unknown public path goes through the same guard: an unauthenticated caller cannot map
	// the public surface either, and a caller with a token learns only that the path is not one
	// of ours. A server with no verifier (a test that wired no player routes) falls back to a
	// plain 404 rather than dereferencing it.
	if s.deps.Player != nil {
		public.Handle("/", s.guardPlayer(http.HandlerFunc(api.NotFound)))
	} else {
		public.HandleFunc("/", api.NotFound)
	}
	internal.HandleFunc("/", api.NotFound)
	return public, internal, nil
}

// guardPlayer is the public listener's guard: it verifies the player token and puts the verified
// identity in the request context before the handler runs. It is the counterpart of
// guardInternal, and the difference between them is the whole difference between the two
// listeners: one authenticates a service by key and role, the other a player by the token Auth
// minted, and nothing about the path moves a call from one to the other.
//
// Every refusal is 401 with the reason as the COM-5 code: a missing, expired or wrong-domain token
// is something the caller can fix by presenting a different one, and the code is the same string
// the platform's other services use for it.
func (s *Server) guardPlayer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, reason := s.deps.Player.Verify(r.Context(), player.BearerToken(r))
		if reason != "" {
			api.WriteError(w, r, http.StatusUnauthorized, reason, player.MessageFor(reason))
			return
		}
		next.ServeHTTP(w, r.WithContext(player.WithIdentity(r.Context(), id)))
	})
}

func (s *Server) httpServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       s.cfg.ReadTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
}

// metricsHandler is the internal-only mux: health, readiness, metrics and pprof.
func (s *Server) metricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", api.Healthz)
	mux.Handle("GET /readyz", api.Readyz(s.readiness))
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

// readiness requires the startup flag and then the injected dependency check.
func (s *Server) readiness(ctx context.Context) error {
	if !s.ready.Load() {
		return errors.New("service is still starting up")
	}
	if s.deps.Ready == nil {
		return nil
	}
	return s.deps.Ready(ctx)
}

// wrap applies the middleware every API listener shares: request ID outermost, then
// the access log and request metric, then panic recovery around the router.
func (s *Server) wrap(listener string, h http.Handler) http.Handler {
	h = s.withRecover(h)
	h = s.withLogAndMetrics(listener, h)
	return withRequestID(h)
}

// withRequestID reuses an inbound X-Request-Id when it is a sane token and mints one
// otherwise, echoes it, and puts it in the context for error bodies and log lines.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if !saneRequestID(id) {
			id = uuid.New().String()
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(api.WithRequestID(r.Context(), id)))
	})
}

// saneRequestID accepts 8 to 64 characters of [A-Za-z0-9-], so a caller cannot put an arbitrary
// string into every log line and error body.
func saneRequestID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// recordWriter remembers the status the handler chose.
type recordWriter struct {
	http.ResponseWriter
	status int
}

func (w *recordWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *recordWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *recordWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// routeLabel is the matched pattern, never the raw path, so labels stay bounded.
func routeLabel(r *http.Request) string {
	if r.Pattern == "" {
		return "unmatched"
	}
	if i := strings.IndexByte(r.Pattern, ' '); i >= 0 {
		return r.Pattern[i+1:]
	}
	return r.Pattern
}

// withLogAndMetrics writes one access-log line and one counter increment per request.
// No header value is logged: the Authorization header is a service key.
func (s *Server) withLogAndMetrics(listener string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recordWriter{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		route := routeLabel(r)
		s.requests.WithLabelValues(listener, route, r.Method, strconv.Itoa(rec.status)).Inc()
		s.log.LogAttrs(r.Context(), slog.LevelInfo, "http_request",
			slog.String("listener", listener),
			slog.String("method", r.Method),
			slog.String("route", route),
			slog.Int("status", rec.status),
			slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000),
			slog.String("request_id", api.RequestID(r.Context())),
		)
	})
}

// withRecover turns a handler panic into a logged, opaque 500.
func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			s.log.LogAttrs(r.Context(), slog.LevelError, "handler_panic",
				slog.Any("panic", v),
				slog.String("stack", string(debug.Stack())),
				slog.String("request_id", api.RequestID(r.Context())),
			)
			api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		}()
		next.ServeHTTP(w, r)
	})
}
