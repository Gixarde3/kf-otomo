// Package server builds and runs the fleet service's three listeners.
//
//   - public (FLEET_LISTEN_ADDR, :8080): /api/admin/fleet* behind admin-auth's staff token and the
//     route's minimum role, proxied by gateway_dev. No player route.
//   - link (FLEET_LINK_ADDR, :7443): the regional link, mutual TLS, the one port of this service that is
//     published on the host (design/40 §6). It takes no token: regions authenticate with certificates.
//   - metrics (FLEET_METRICS_ADDR, :9090): /healthz, /readyz, /metrics and pprof, otomo-net only.
package server

import (
	"context"
	"crypto/tls"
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

	"github.com/otomo-live/otomo/services/fleet/internal/api"
	"github.com/otomo-live/otomo/services/fleet/internal/auth"
)

const readHeaderTimeout = 5 * time.Second

// Config is the listener part of the configuration.
type Config struct {
	ListenAddr, LinkAddr, MetricsAddr      string
	ReadTimeout, WriteTimeout, IdleTimeout time.Duration
	ShutdownTimeout                        time.Duration
	LinkHandler                            http.Handler
	LinkTLS                                *tls.Config
	Handlers                               map[string]http.Handler
	// Internal are routes for the control plane's own services (the relay, design/43 §6),
	// mounted without the staff check: they carry the caller's service key through.
	Internal                                   map[string]http.Handler
	StaffVerifier                              *auth.Verifier
	Ready                                      func(ctx context.Context) error
	Collectors                                 []prometheus.Collector
	Version                                    string
	Logger                                     *slog.Logger
	PublicListener, LinkListener, MetricsLocal net.Listener // optional, for tests
}

// Server owns the listeners.
type Server struct {
	cfg      Config
	log      *slog.Logger
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	rejected *prometheus.CounterVec
	ready    atomic.Bool

	started                    chan struct{}
	mu                         sync.Mutex
	publicAddr, link, metricsA net.Addr
}

// New returns a Server. /readyz answers 503 until SetReady.
func New(cfg Config) *Server {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	reg := prometheus.NewRegistry()
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fleet_http_requests_total",
		Help: "Staff HTTP requests handled, by route pattern, method and status.",
	}, []string{"route", "method", "status"})
	rejected := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fleet_token_rejected_total",
		Help: "Staff tokens refused, by reason.",
	}, []string{"reason"})
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleet_build_info",
		Help: "Build information; the sample value is always 1.",
	}, []string{"version"})
	build.WithLabelValues(cfg.Version).Set(1)
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}), requests, rejected, build)
	for _, c := range cfg.Collectors {
		reg.MustRegister(c)
	}
	return &Server{cfg: cfg, log: log, registry: reg, requests: requests, rejected: rejected, started: make(chan struct{})}
}

// SetReady flips the start-up half of /readyz.
func (s *Server) SetReady(ready bool) { s.ready.Store(ready) }

// Started is closed once every listener is bound.
func (s *Server) Started() <-chan struct{} { return s.started }

// Addrs are the bound addresses, meaningful once Started is closed.
func (s *Server) Addrs() (public, link, metrics net.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publicAddr, s.link, s.metricsA
}

// Handler is the public router, wrapped.
func (s *Server) Handler() (http.Handler, error) {
	mux, err := s.mux()
	if err != nil {
		return nil, err
	}
	return s.wrap(mux), nil
}

// Run binds the listeners and serves until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	public, err := s.Handler()
	if err != nil {
		return err
	}
	type bound struct {
		name string
		ln   net.Listener
		srv  *http.Server
	}
	listen := func(name, addr string, given net.Listener) (net.Listener, error) {
		if given != nil {
			return given, nil
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("listen on %s %q: %w", name, addr, err)
		}
		return ln, nil
	}
	var all []bound
	closeAll := func() {
		for _, b := range all {
			_ = b.ln.Close()
		}
	}
	for _, l := range []struct {
		name, addr string
		given      net.Listener
		h          http.Handler
		tls        *tls.Config
	}{
		{"FLEET_LISTEN_ADDR", s.cfg.ListenAddr, s.cfg.PublicListener, public, nil},
		{"FLEET_LINK_ADDR", s.cfg.LinkAddr, s.cfg.LinkListener, s.cfg.LinkHandler, s.cfg.LinkTLS},
		{"FLEET_METRICS_ADDR", s.cfg.MetricsAddr, s.cfg.MetricsLocal, s.metricsHandler(), nil},
	} {
		ln, err := listen(l.name, l.addr, l.given)
		if err != nil {
			closeAll()
			return err
		}
		srv := s.httpServer(l.h)
		if l.tls != nil {
			srv.TLSConfig = l.tls
			ln = tls.NewListener(ln, l.tls)
		}
		all = append(all, bound{l.name, ln, srv})
	}
	s.mu.Lock()
	s.publicAddr, s.link, s.metricsA = all[0].ln.Addr(), all[1].ln.Addr(), all[2].ln.Addr()
	s.mu.Unlock()
	close(s.started)

	g, groupCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		<-groupCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
		defer cancel()
		var errs []error
		for _, b := range all {
			errs = append(errs, b.srv.Shutdown(shutdownCtx))
		}
		return errors.Join(errs...)
	})
	for _, b := range all {
		g.Go(func() error {
			if err := b.srv.Serve(b.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("%s listener: %w", b.name, err)
			}
			return nil
		})
	}
	return g.Wait()
}

func (s *Server) mux() (*http.ServeMux, error) {
	mux := http.NewServeMux()
	seen := map[string]bool{}
	for _, rt := range api.AllRoutes() {
		if seen[rt.Pattern()] {
			return nil, fmt.Errorf("route %q is registered twice", rt.Pattern())
		}
		seen[rt.Pattern()] = true
		h, ok := s.cfg.Handlers[rt.Pattern()]
		if !ok || h == nil {
			return nil, fmt.Errorf("route %q has no handler", rt.Pattern())
		}
		mux.Handle(rt.Pattern(), s.guardStaff(rt.MinRole, h))
	}
	for p := range s.cfg.Handlers {
		if !seen[p] {
			return nil, fmt.Errorf("handler %q has no route in the table", p)
		}
	}
	for p, h := range s.cfg.Internal {
		if seen[p] {
			return nil, fmt.Errorf("route %q is registered twice", p)
		}
		mux.Handle(p, h)
	}
	mux.HandleFunc("/", api.NotFound)
	return mux, nil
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
	if s.cfg.Ready == nil {
		return nil
	}
	return s.cfg.Ready(ctx)
}

func (s *Server) guardStaff(min auth.Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.StaffVerifier == nil {
			api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		id, reason := s.cfg.StaffVerifier.Verify(r.Context(), auth.BearerToken(r))
		if reason != "" {
			s.rejected.WithLabelValues(reason).Inc()
			api.WriteError(w, r, http.StatusUnauthorized, reason, auth.MessageFor(reason))
			return
		}
		// gateway_dev's scope gate already closes /api/admin/fleet to service accounts (its allow-list
		// does not name it); this is the same rule where the CA is.
		if id.ServiceAccount != "" {
			s.rejected.WithLabelValues("scope_denied").Inc()
			api.WriteError(w, r, http.StatusForbidden, "scope_denied", "a service account may not use fleet routes")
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
				s.log.LogAttrs(r.Context(), slog.LevelError, "handler_panic", slog.Any("panic", v),
					slog.String("stack", string(debug.Stack())), slog.String("request_id", api.RequestID(r.Context())))
				api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
