// Package server builds and runs the ops service's three listeners (02-ops-gates R3).
//
//   - public (OPS_LISTEN_ADDR, :8080): no routes in M2. Every path is a 404, so a
//     gateway pointed here by mistake learns nothing.
//   - internal (OPS_INTERNAL_ADDR, :8081): the snapshot, behind service keys, and
//     the admin API (maintenance), behind its own role-key set. No port is
//     published; the only route to it is gateway_dev's /api/admin/ops/ prefix, and
//     player traffic never reaches it.
//   - metrics (OPS_METRICS_ADDR, :9090): /healthz, /readyz, /metrics and pprof, with no
//     authentication, so it too stays on otomo-net.
//
// All three start together and shut down together against one deadline.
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

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/config"
)

// readHeaderTimeout is the slowloris guard, shorter than any read budget a real
// handler needs.
const readHeaderTimeout = 5 * time.Second

// Deps is everything the server needs from outside. Every field is optional.
type Deps struct {
	// Internal is the internal listener's router; nil serves 404 for everything.
	Internal http.Handler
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
		Name: "ops_http_requests_total",
		Help: "HTTP requests handled, by listener, route, method and status.",
	}, []string{"listener", "route", "method", "status"})
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "ops_build_info",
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
// down within cfg.ShutdownTimeout. A port already in use is a plain error, returned
// before anything serves.
func (s *Server) Run(ctx context.Context) error {
	addrs := []struct{ name, addr string }{
		{"OPS_LISTEN_ADDR", s.cfg.ListenAddr},
		{"OPS_INTERNAL_ADDR", s.cfg.InternalAddr},
		{"OPS_METRICS_ADDR", s.cfg.MetricsAddr},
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

	internal := s.deps.Internal
	if internal == nil {
		internal = http.HandlerFunc(api.NotFound)
	}
	servers := []*http.Server{
		s.httpServer(s.wrap("public", http.HandlerFunc(api.NotFound))),
		s.httpServer(s.wrap("internal", internal)),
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

// saneRequestID accepts 8 to 64 characters of [A-Za-z0-9-], so a caller cannot put an
// arbitrary string into every log line and error body.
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
