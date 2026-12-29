// Package server builds and runs the telemetry service's two listeners.
//
//   - public (TELEMETRY_LISTEN_ADDR, :8080): /api/player/telemetry/* behind the player token guard and
//     /api/admin/telemetry/* behind admin-auth's staff token and the route's minimum role. The two
//     gateways forward their prefixes and strip nothing, so the paths registered here are the paths a
//     caller asks for.
//   - metrics (TELEMETRY_METRICS_ADDR, :9090): /healthz, /readyz, /metrics and pprof, unauthenticated,
//     reachable on otomo-net only.
//
// There is no internal listener and no service key: nothing but a client (through the gateway) and
// staff (through gateway_dev) calls this service.
//
// Routing is generated from api.Routes() and each route is wrapped with the guard its group names, so
// adding a route to the table cannot add an unauthenticated one: the only way a handler reaches the
// listener is through the switch below.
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

	"github.com/otomo-live/otomo/services/telemetry/internal/api"
	"github.com/otomo-live/otomo/services/telemetry/internal/auth"
	"github.com/otomo-live/otomo/services/telemetry/internal/config"
	"github.com/otomo-live/otomo/services/telemetry/internal/servicekey"
)

// readHeaderTimeout is the slowloris guard.
const readHeaderTimeout = 5 * time.Second

// Deps is everything the server needs from outside.
type Deps struct {
	// Handlers is one handler per route pattern from api.Routes(). A pattern with no handler is a
	// start-up failure, not a 404.
	Handlers map[string]http.Handler
	// InternalHandlers is one handler per pattern of api.InternalRoutes(), served on
	// TELEMETRY_INTERNAL_ADDR behind InternalKey. Nil, or no internal address, runs no internal
	// listener.
	InternalHandlers map[string]http.Handler
	InternalKey      servicekey.Key
	// Verifier checks player tokens; StaffVerifier checks staff tokens. Nil means the routes of that
	// group answer 500 rather than admitting the request.
	Verifier      *auth.Verifier
	StaffVerifier *auth.Verifier
	// Ready is the dependency half of /readyz, called only once SetReady(true).
	Ready      func(ctx context.Context) error
	Collectors []prometheus.Collector
	Version    string
	Logger     *slog.Logger
}

// Server owns the listeners and the metrics registry behind them.
type Server struct {
	cfg      config.Config
	deps     Deps
	log      *slog.Logger
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	rejected *prometheus.CounterVec
	ready    atomic.Bool

	started             chan struct{}
	mu                  sync.Mutex
	publicAddr, metrics net.Addr
}

// New returns a Server with its registry built. /readyz answers 503 until SetReady.
func New(cfg config.Config, deps Deps) *Server {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	reg := prometheus.NewRegistry()
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "telemetry_http_requests_total",
		Help: "HTTP requests handled, by route pattern, method and status.",
	}, []string{"route", "method", "status"})
	rejected := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "telemetry_token_rejected_total",
		Help: "Tokens refused, by reason. The reason is also the error code in the body.",
	}, []string{"reason"})
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "telemetry_build_info",
		Help: "Build information; the sample value is always 1.",
	}, []string{"version"})
	build.WithLabelValues(deps.Version).Set(1)
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}), requests, rejected, build)
	for _, c := range deps.Collectors {
		reg.MustRegister(c)
	}
	return &Server{cfg: cfg, deps: deps, log: log, registry: reg, requests: requests, rejected: rejected, started: make(chan struct{})}
}

// SetReady flips the startup half of /readyz.
func (s *Server) SetReady(ready bool) { s.ready.Store(ready) }

// Started is closed once both listeners are bound.
func (s *Server) Started() <-chan struct{} { return s.started }

// PublicAddr and MetricsAddr are the bound addresses, meaningful once Started is closed.
func (s *Server) PublicAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publicAddr
}

func (s *Server) MetricsAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metrics
}

// Handler returns the public router (wrapped), for tests that do not want a listener.
func (s *Server) Handler() (http.Handler, error) {
	mux, err := s.mux()
	if err != nil {
		return nil, err
	}
	return s.wrap(mux), nil
}

// Run binds the listeners and serves until ctx is cancelled, then shuts down within ShutdownTimeout.
func (s *Server) Run(ctx context.Context) error {
	public, err := s.Handler()
	if err != nil {
		return err
	}
	addrs := []struct{ name, addr string }{
		{"TELEMETRY_LISTEN_ADDR", s.cfg.ListenAddr},
		{"TELEMETRY_METRICS_ADDR", s.cfg.MetricsAddr},
	}
	var internal http.Handler
	if s.internalOn() {
		if internal, err = s.InternalHandler(); err != nil {
			return err
		}
		addrs = append(addrs, struct{ name, addr string }{"TELEMETRY_INTERNAL_ADDR", s.cfg.InternalAddr})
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
	servers := []*http.Server{s.httpServer(public), s.httpServer(s.metricsHandler())}
	if internal != nil {
		servers = append(servers, s.httpServer(internal))
	}

	s.mu.Lock()
	s.publicAddr, s.metrics = lns[0].Addr(), lns[1].Addr()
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

// mux builds the public router from the route table, guarding each route with the one its group names.
func (s *Server) mux() (*http.ServeMux, error) {
	mux := http.NewServeMux()
	routes := api.Routes()
	seen := make(map[string]bool, len(routes))
	for _, rt := range routes {
		if seen[rt.Pattern()] {
			return nil, fmt.Errorf("route %q is registered twice", rt.Pattern())
		}
		seen[rt.Pattern()] = true
		handler, ok := s.deps.Handlers[rt.Pattern()]
		if !ok || handler == nil {
			return nil, fmt.Errorf("route %q has no handler", rt.Pattern())
		}
		switch rt.Group {
		case api.GroupPlayer:
			mux.Handle(rt.Pattern(), s.guardPlayer(handler))
		case api.GroupStaff:
			mux.Handle(rt.Pattern(), s.guardStaff(rt.MinRole, handler))
		default:
			return nil, fmt.Errorf("route %q has unknown group %v", rt.Pattern(), rt.Group)
		}
	}
	for pattern := range s.deps.Handlers {
		if !seen[pattern] {
			return nil, fmt.Errorf("handler %q has no route in the table", pattern)
		}
	}
	mux.HandleFunc("/", api.NotFound)
	return mux, nil
}

// internalOn reports whether Run starts the internal listener: an address and its handlers.
func (s *Server) internalOn() bool {
	return s.cfg.InternalAddr != "" && s.deps.InternalHandlers != nil
}

// InternalHandler assembles the internal listener: the subject routes, each behind the privacy key,
// inside the same request ID, log, metrics and recovery as the public routes. The catch-all answers
// 404 without asking for a key, as every other otomo internal listener does.
func (s *Server) InternalHandler() (http.Handler, error) {
	mux := http.NewServeMux()
	for _, rt := range api.InternalRoutes() {
		h, ok := s.deps.InternalHandlers[rt.Pattern]
		if !ok || h == nil {
			return nil, fmt.Errorf("internal route %q has no handler", rt.Pattern)
		}
		if rt.Class != "internal" {
			return nil, fmt.Errorf("internal route %q has class %q, want internal", rt.Pattern, rt.Class)
		}
		mux.Handle(rt.Pattern, s.deps.InternalKey.Require(func(w http.ResponseWriter, r *http.Request) {
			api.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "a service key is required")
		}, h))
	}
	mux.HandleFunc("/", api.NotFound)
	return s.wrap(mux), nil
}

func (s *Server) httpServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       s.cfg.ReadTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
		MaxHeaderBytes:    16 << 10,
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

func (s *Server) readiness(ctx context.Context) error {
	if !s.ready.Load() {
		return errors.New("service is still starting up")
	}
	if s.deps.Ready == nil {
		return nil
	}
	return s.deps.Ready(ctx)
}

// --- guards ----------------------------------------------------------------------------------

func (s *Server) guardPlayer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.deps.Verifier == nil {
			s.log.LogAttrs(r.Context(), slog.LevelError, "no player token verifier configured; refusing the request",
				slog.String("route", routeLabel(r)), slog.String("request_id", api.RequestID(r.Context())))
			api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		id, reason := s.deps.Verifier.Verify(r.Context(), auth.BearerToken(r))
		if reason != "" {
			s.rejected.WithLabelValues(reason).Inc()
			api.WriteError(w, r, http.StatusUnauthorized, reason, auth.MessageFor(reason))
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
	})
}

func (s *Server) guardStaff(min auth.Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.deps.StaffVerifier == nil {
			s.log.LogAttrs(r.Context(), slog.LevelError, "no staff token verifier configured; refusing the request",
				slog.String("route", routeLabel(r)), slog.String("request_id", api.RequestID(r.Context())))
			api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		id, reason := s.deps.StaffVerifier.Verify(r.Context(), auth.BearerToken(r))
		if reason != "" {
			s.rejected.WithLabelValues(reason).Inc()
			api.WriteError(w, r, http.StatusUnauthorized, reason, auth.MessageFor(reason))
			return
		}
		// gateway_dev's scope gate already closes /api/admin/telemetry/ to service accounts (crash
		// reports and logs are text from players' machines); this is the same rule where the data is.
		if id.ServiceAccount != "" {
			s.rejected.WithLabelValues("scope_denied").Inc()
			api.WriteError(w, r, http.StatusForbidden, "scope_denied", "a service account may not use telemetry routes")
			return
		}
		if !id.HasRoleAtLeast(min) {
			s.rejected.WithLabelValues("insufficient_role").Inc()
			api.WriteError(w, r, http.StatusForbidden, "insufficient_role", "this account's role is below the minimum for this route")
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
	})
}

// --- middleware ------------------------------------------------------------------------------

func (s *Server) wrap(h http.Handler) http.Handler {
	h = s.withRecover(h)
	h = s.withLogAndMetrics(h)
	return withRequestID(h)
}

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

// routeLabel is the matched pattern's path, never the raw path, so labels stay bounded.
func routeLabel(r *http.Request) string {
	if r.Pattern == "" {
		return "unmatched"
	}
	if i := strings.IndexByte(r.Pattern, ' '); i >= 0 {
		return r.Pattern[i+1:]
	}
	return r.Pattern
}

// withLogAndMetrics writes one access-log line and one counter increment per request. No header value,
// no query string and no body field is logged, and the client address is not read at all: it is not
// stored anywhere in this service.
func (s *Server) withLogAndMetrics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recordWriter{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		route := routeLabel(r)
		s.requests.WithLabelValues(route, r.Method, strconv.Itoa(rec.status)).Inc()
		s.log.LogAttrs(r.Context(), slog.LevelInfo, "http_request",
			slog.String("method", r.Method),
			slog.String("route", route),
			slog.Int("status", rec.status),
			slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000),
			slog.String("request_id", api.RequestID(r.Context())),
		)
	})
}

func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			s.log.LogAttrs(r.Context(), slog.LevelError, "handler_panic",
				slog.Any("panic", v), slog.String("stack", string(debug.Stack())),
				slog.String("request_id", api.RequestID(r.Context())))
			api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		}()
		next.ServeHTTP(w, r)
	})
}
