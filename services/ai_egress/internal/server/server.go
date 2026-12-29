// Package server builds and runs the AI egress service's three listeners.
//
//   - public (AI_EGRESS_LISTEN_ADDR, :8080): /api/admin/ai/* behind admin-auth's staff token and the
//     route's minimum role, forwarded by gateway_dev with the prefix unchanged.
//   - internal (AI_EGRESS_INTERNAL_ADDR, :8081): /internal/ai/v1/* behind a service key. Never routed
//     by a gateway.
//   - metrics (AI_EGRESS_METRICS_ADDR, :9090): /healthz, /readyz, /metrics, unauthenticated, on
//     otomo-net only.
//
// Routing is generated from api.Routes(), and each route is wrapped with its group's guard, so a
// route cannot be added without one.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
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

	"github.com/otomo-live/otomo/services/ai_egress/internal/api"
	"github.com/otomo-live/otomo/services/ai_egress/internal/auth"
	"github.com/otomo-live/otomo/services/ai_egress/internal/config"
	"github.com/otomo-live/otomo/services/ai_egress/internal/servicekey"
)

const readHeaderTimeout = 5 * time.Second

// Deps is everything the server needs from outside.
type Deps struct {
	Handlers      map[string]http.Handler
	StaffVerifier *auth.Verifier
	// Keys are the service keys the internal listener accepts. Nil refuses every internal call.
	Keys       *servicekey.Keys
	Ready      func(ctx context.Context) error
	Collectors []prometheus.Collector
	Version    string
	Logger     *slog.Logger
}

// Server owns the listeners.
type Server struct {
	cfg      config.Config
	deps     Deps
	log      *slog.Logger
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	rejected *prometheus.CounterVec
	ready    atomic.Bool

	started chan struct{}
	mu      sync.Mutex
	addrs   []net.Addr
}

// New returns a Server with its registry built.
func New(cfg config.Config, deps Deps) *Server {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	reg := prometheus.NewRegistry()
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ai_egress_http_requests_total",
		Help: "HTTP requests handled, by route pattern, method and status.",
	}, []string{"route", "method", "status"})
	rejected := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ai_egress_token_rejected_total",
		Help: "Tokens and service keys refused, by reason.",
	}, []string{"reason"})
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "ai_egress_build_info",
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

// Started is closed once every listener is bound.
func (s *Server) Started() <-chan struct{} { return s.started }

// Addrs are the bound addresses (public, internal, metrics), once Started is closed.
func (s *Server) Addrs() []net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]net.Addr(nil), s.addrs...)
}

// Handlers returns the public and internal routers, wrapped, for tests without listeners.
func (s *Server) Handlers() (public, internal http.Handler, err error) {
	pub, in, err := s.muxes()
	if err != nil {
		return nil, nil, err
	}
	return s.wrap(pub), s.wrap(in), nil
}

// Run binds the listeners and serves until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	public, internal, err := s.Handlers()
	if err != nil {
		return err
	}
	specs := []struct {
		name, addr string
		h          http.Handler
	}{
		{"AI_EGRESS_LISTEN_ADDR", s.cfg.ListenAddr, public},
		{"AI_EGRESS_INTERNAL_ADDR", s.cfg.InternalAddr, internal},
		{"AI_EGRESS_METRICS_ADDR", s.cfg.MetricsAddr, s.metricsHandler()},
	}
	lns := make([]net.Listener, 0, len(specs))
	for _, sp := range specs {
		ln, err := net.Listen("tcp", sp.addr)
		if err != nil {
			for _, l := range lns {
				_ = l.Close()
			}
			return fmt.Errorf("listen on %s %q: %w", sp.name, sp.addr, err)
		}
		lns = append(lns, ln)
	}
	servers := make([]*http.Server, len(specs))
	s.mu.Lock()
	for i, sp := range specs {
		servers[i] = s.httpServer(sp.h)
		s.addrs = append(s.addrs, lns[i].Addr())
	}
	s.mu.Unlock()
	close(s.started)

	g, groupCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		<-groupCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
		defer cancel()
		var all []error
		for _, srv := range servers {
			all = append(all, srv.Shutdown(shutdownCtx))
		}
		return errors.Join(all...)
	})
	for i, srv := range servers {
		g.Go(func() error {
			if err := srv.Serve(lns[i]); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("%s listener: %w", specs[i].name, err)
			}
			return nil
		})
	}
	return g.Wait()
}

func (s *Server) muxes() (*http.ServeMux, *http.ServeMux, error) {
	pub, in := http.NewServeMux(), http.NewServeMux()
	seen := map[string]bool{}
	for _, rt := range api.Routes() {
		if seen[rt.Pattern()] {
			return nil, nil, fmt.Errorf("route %q is registered twice", rt.Pattern())
		}
		seen[rt.Pattern()] = true
		h, ok := s.deps.Handlers[rt.Pattern()]
		if !ok || h == nil {
			return nil, nil, fmt.Errorf("route %q has no handler", rt.Pattern())
		}
		switch rt.Group {
		case api.GroupStaff:
			if !strings.HasPrefix(rt.Path, api.AdminPrefix+"/") {
				return nil, nil, fmt.Errorf("staff route %q is outside %s", rt.Pattern(), api.AdminPrefix)
			}
			pub.Handle(rt.Pattern(), s.guardStaff(rt.MinRole, h))
		case api.GroupInternal:
			if !strings.HasPrefix(rt.Path, api.InternalPrefix+"/") {
				return nil, nil, fmt.Errorf("internal route %q is outside %s", rt.Pattern(), api.InternalPrefix)
			}
			in.Handle(rt.Pattern(), s.guardService(servicekey.Role(rt.Service), h))
		default:
			return nil, nil, fmt.Errorf("route %q has unknown group %v", rt.Pattern(), rt.Group)
		}
	}
	for pattern := range s.deps.Handlers {
		if !seen[pattern] {
			return nil, nil, fmt.Errorf("handler %q has no route in the table", pattern)
		}
	}
	pub.HandleFunc("/", api.NotFound)
	in.HandleFunc("/", api.NotFound)
	return pub, in, nil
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

func (s *Server) metricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", api.Healthz)
	mux.Handle("GET /readyz", api.Readyz(s.readiness))
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.registry, promhttp.HandlerOpts{}))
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

// --- guards ------------------------------------------------------------------------------------

func (s *Server) guardStaff(min auth.Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.deps.StaffVerifier == nil {
			api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		id, reason := s.deps.StaffVerifier.Verify(r.Context(), auth.BearerToken(r))
		if reason != "" {
			s.rejected.WithLabelValues(reason).Inc()
			api.WriteError(w, r, http.StatusUnauthorized, reason, auth.MessageFor(reason))
			return
		}
		// The kill switch is a person's decision: a service account (an agent's token) may read the
		// status and spend its role's budget, never stop or restart AI features.
		if id.ServiceAccount != "" && min >= auth.RoleAdmin {
			s.rejected.WithLabelValues("scope_denied").Inc()
			api.WriteError(w, r, http.StatusForbidden, "scope_denied", "a service account may not use the kill switch")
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

func (s *Server) guardService(role servicekey.Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, status := s.deps.Keys.Authorize(r.Header.Get("Authorization"), role); status != 0 {
			s.rejected.WithLabelValues("service_key").Inc()
			code := "unauthorized"
			if status == http.StatusForbidden {
				code = "forbidden"
			}
			api.WriteError(w, r, status, code, "this route takes the "+string(role)+" service key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- middleware --------------------------------------------------------------------------------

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

func routeLabel(r *http.Request) string {
	if r.Pattern == "" {
		return "unmatched"
	}
	if i := strings.IndexByte(r.Pattern, ' '); i >= 0 {
		return r.Pattern[i+1:]
	}
	return r.Pattern
}

// withLogAndMetrics logs one line per request: no header, query or body value, since bodies here are
// text on its way to a provider.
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
			slog.String("method", r.Method), slog.String("route", route), slog.Int("status", rec.status),
			slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000),
			slog.String("request_id", api.RequestID(r.Context())))
	})
}

func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.log.LogAttrs(r.Context(), slog.LevelError, "handler_panic",
					slog.Any("panic", v), slog.String("stack", string(debug.Stack())))
				api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
