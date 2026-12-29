package hop

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
)

const (
	dialTimeout       = 5 * time.Second
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
)

type peerKey struct{}

// Hop is one host's hop: its serve listener and its forward listeners.
type Hop struct {
	cfg   *Config
	creds *Credentials
	log   *slog.Logger

	peerAllow map[string][]netip.Prefix
	// anyPeer is every peer's allow-list together: what the serve listener accepts a connection from
	// before it knows which peer it is.
	anyPeer []netip.Prefix
	// served is route -> peers that may use it -> target.
	served map[string]servedRoute
	// forwards is listen address -> name -> route.
	forwards map[string]map[string]forwardRoute

	refused atomic.Int64
	ready   atomic.Bool
}

type servedRoute struct {
	peers map[string]bool
	proxy *httputil.ReverseProxy
}

type forwardRoute struct {
	route string
	from  []netip.Prefix
	proxy *httputil.ReverseProxy
}

// New builds a hop from a validated configuration and its credentials.
func New(cfg *Config, creds *Credentials, log *slog.Logger) (*Hop, error) {
	if log == nil {
		log = slog.Default()
	}
	h := &Hop{cfg: cfg, creds: creds, log: log, peerAllow: map[string][]netip.Prefix{}, served: map[string]servedRoute{}, forwards: map[string]map[string]forwardRoute{}}
	peerAddr := map[string]string{}
	for _, p := range cfg.Peers {
		h.peerAllow[p.Name] = prefixes(p.AllowFrom)
		h.anyPeer = append(h.anyPeer, h.peerAllow[p.Name]...)
		peerAddr[p.Name] = p.Addr
	}
	for _, s := range cfg.Serve {
		to := s.To
		if to == "" {
			to = "http://" + s.Route
		}
		target, err := url.Parse(to)
		if err != nil {
			return nil, err
		}
		ps := map[string]bool{}
		for _, p := range s.Peers {
			ps[p] = true
		}
		h.served[s.Route] = servedRoute{peers: ps, proxy: h.reverseProxy(target, &http.Transport{
			Proxy: nil, DialContext: (&net.Dialer{Timeout: dialTimeout}).DialContext,
			MaxIdleConnsPerHost: 32, IdleConnTimeout: 90 * time.Second,
		}, "")}
	}
	transports := map[string]*http.Transport{}
	for _, f := range cfg.Forward {
		port, _ := listenPort(f.Listen)
		tr, ok := transports[f.Peer]
		if !ok {
			tr = h.peerTransport(f.Peer, peerAddr[f.Peer])
			transports[f.Peer] = tr
		}
		if h.forwards[f.Listen] == nil {
			h.forwards[f.Listen] = map[string]forwardRoute{}
		}
		peerURL := &url.URL{Scheme: "https", Host: peerAddr[f.Peer]}
		for _, n := range f.Names {
			route := n + ":" + port
			h.forwards[f.Listen][n] = forwardRoute{route: route, from: prefixes(f.From), proxy: h.reverseProxy(peerURL, tr, route)}
		}
	}
	return h, nil
}

// reverseProxy forwards to target. With route set it is the forward side: the route header is set
// and the Host kept as the caller sent it, so the far side's service sees its own name.
func (h *Hop) reverseProxy(target *url.URL, tr http.RoundTripper, route string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			host := pr.In.Host
			pr.SetURL(target)
			pr.Out.URL.Path, pr.Out.URL.RawPath = pr.In.URL.Path, pr.In.URL.RawPath
			// Transparent: the caller's Host and forwarding headers go through as they came.
			pr.Out.Host = host
			for _, k := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded"} {
				if v, ok := pr.In.Header[k]; ok {
					pr.Out.Header[k] = v
				}
			}
			pr.Out.Header.Del(RouteHeader)
			if route != "" {
				pr.Out.Header.Set(RouteHeader, route)
			}
		},
		Transport:     tr,
		FlushInterval: -1, // long-polls and server-sent events go through as they are written
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(r.Context().Err(), context.Canceled) {
				return
			}
			h.log.Warn("hop: upstream failed", slog.String("route", route), slog.String("host", r.Host), slog.Any("error", err))
			http.Error(w, "the hop cannot reach that service", http.StatusBadGateway)
		},
	}
}

// peerTransport dials one peer over mutual TLS and accepts only that peer's hop certificate.
func (h *Hop) peerTransport(peer, addr string) *http.Transport {
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{h.creds.Cert},
		RootCAs:      h.creds.Pool,
		ServerName:   peer, // a hop certificate carries its host name as a DNS SAN
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the peer presented no certificate")
			}
			if name, err := pki.HopOf(cs.PeerCertificates[0]); err != nil || name != peer {
				return fmt.Errorf("the hop at %s is not %s", addr, peer)
			}
			return nil
		},
	}
	return &http.Transport{
		Proxy:               nil,
		TLSClientConfig:     tlsCfg,
		ForceAttemptHTTP2:   true,
		DialContext:         (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: dialTimeout,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}
}

// ServeTLSConfig is the serve listener's TLS: version 1.3, a client certificate from the hop CA,
// naming a peer, from that peer's addresses. The address check is repeated here, with the peer
// known, after the accept-time check that the address is any peer's.
func (h *Hop) ServeTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{h.creds.Cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    h.creds.Pool,
		NextProtos:   []string{"h2", "http/1.1"},
	}
}

// verifyPeer names the peer a connection's certificate belongs to, or refuses it.
func (h *Hop) verifyPeer(cs tls.ConnectionState, remote string) (string, error) {
	if len(cs.PeerCertificates) == 0 {
		return "", errors.New("no client certificate")
	}
	leaf := cs.PeerCertificates[0]
	if !hasUsage(leaf, x509.ExtKeyUsageClientAuth) {
		return "", errors.New("the certificate is not for client authentication")
	}
	name, err := pki.HopOf(leaf)
	if err != nil {
		return "", err
	}
	list, ok := h.peerAllow[name]
	if !ok {
		return "", fmt.Errorf("host %q is not a peer of this host", name)
	}
	if !allowed(list, remote) {
		return "", fmt.Errorf("host %q may not connect from %s", name, remote)
	}
	return name, nil
}

func hasUsage(c *x509.Certificate, u x509.ExtKeyUsage) bool {
	for _, x := range c.ExtKeyUsage {
		if x == u {
			return true
		}
	}
	return false
}

// ServeHandler serves the routes this host offers to its peers. The peer is on the context, put
// there by the connection's verified certificate.
func (h *Hop) ServeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, _ := r.Context().Value(peerKey{}).(string)
		if peer == "" && r.TLS != nil {
			// The listener's ConnContext could not name it; ServeTLS paths in tests reach here.
			p, err := h.verifyPeer(*r.TLS, r.RemoteAddr)
			if err != nil {
				h.refuse(w, r, http.StatusForbidden, "peer refused: "+err.Error())
				return
			}
			peer = p
		}
		if peer == "" {
			h.refuse(w, r, http.StatusForbidden, "this listener serves peers over mutual TLS only")
			return
		}
		route := r.Header.Get(RouteHeader)
		s, ok := h.served[route]
		if !ok || !s.peers[peer] {
			h.refuse(w, r, http.StatusForbidden, fmt.Sprintf("route %q is not served to %s", route, peer))
			return
		}
		s.proxy.ServeHTTP(w, r)
	})
}

// ForwardHandler serves one forward listener.
func (h *Hop) ForwardHandler(listen string) http.Handler {
	routes := h.forwards[listen]
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.Host
		if hn, _, err := net.SplitHostPort(name); err == nil {
			name = hn
		}
		fr, ok := routes[strings.ToLower(name)]
		if !ok {
			h.refuse(w, r, http.StatusNotFound, fmt.Sprintf("the hop forwards no service called %q on this port", name))
			return
		}
		if !allowed(fr.from, r.RemoteAddr) {
			h.refuse(w, r, http.StatusForbidden, fmt.Sprintf("%s may not be called from %s", fr.route, r.RemoteAddr))
			return
		}
		fr.proxy.ServeHTTP(w, r)
	})
}

func (h *Hop) refuse(w http.ResponseWriter, r *http.Request, status int, why string) {
	h.refused.Add(1)
	h.log.Warn("hop: refused", slog.Int("status", status), slog.String("remote", r.RemoteAddr), slog.String("host", r.Host), slog.String("reason", why))
	http.Error(w, why, status)
}

// Refused counts refusals since start.
func (h *Hop) Refused() int64 { return h.refused.Load() }

// ServeListener wraps ln: a connection from an address that is no peer's is closed at once, before
// a byte of TLS, and every other is a TLS server connection.
func (h *Hop) ServeListener(ln net.Listener) net.Listener {
	return tls.NewListener(&filterListener{Listener: ln, allow: h.anyPeer, refused: &h.refused, log: h.log}, h.ServeTLSConfig())
}

type filterListener struct {
	net.Listener
	allow   []netip.Prefix
	refused *atomic.Int64
	log     *slog.Logger
}

func (l *filterListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if allowed(l.allow, c.RemoteAddr().String()) {
			return c, nil
		}
		l.refused.Add(1)
		l.log.Warn("hop: connection from an address that is no peer's, closed", slog.String("remote", c.RemoteAddr().String()))
		_ = c.Close()
	}
}

// serveServer is the http.Server of the serve listener. Its ConnContext completes the handshake and
// names the peer, so an unverified connection never reaches a handler.
func (h *Hop) serveServer() *http.Server {
	return &http.Server{
		Handler:           h.ServeHandler(),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(h.log.Handler(), slog.LevelWarn),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			tc, ok := c.(*tls.Conn)
			if !ok {
				return ctx
			}
			hctx, cancel := context.WithTimeout(ctx, readHeaderTimeout)
			defer cancel()
			if err := tc.HandshakeContext(hctx); err != nil {
				return ctx
			}
			peer, err := h.verifyPeer(tc.ConnectionState(), c.RemoteAddr().String())
			if err != nil {
				h.refused.Add(1)
				h.log.Warn("hop: peer refused", slog.String("remote", c.RemoteAddr().String()), slog.Any("error", err))
				_ = c.Close()
				return ctx
			}
			return context.WithValue(ctx, peerKey{}, peer)
		},
	}
}

// Run serves every listener until ctx ends.
func (h *Hop) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)
	var servers []*http.Server
	start := func(addr string, srv *http.Server, wrap func(net.Listener) net.Listener) error {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen on %s: %w", addr, err)
		}
		if wrap != nil {
			ln = wrap(ln)
		}
		servers = append(servers, srv)
		g.Go(func() error {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
		return nil
	}
	if h.cfg.Listen != "" {
		if err := start(h.cfg.Listen, h.serveServer(), h.ServeListener); err != nil {
			return err
		}
	}
	for listen := range h.forwards {
		srv := &http.Server{Handler: h.ForwardHandler(listen), ReadHeaderTimeout: readHeaderTimeout, IdleTimeout: idleTimeout,
			ErrorLog: slog.NewLogLogger(h.log.Handler(), slog.LevelWarn)}
		if err := start(listen, srv, nil); err != nil {
			return err
		}
	}
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	health.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !h.ready.Load() {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, "ok\nrefused %d\n", h.refused.Load())
	})
	if err := start(h.cfg.HealthListen, &http.Server{Handler: health, ReadHeaderTimeout: readHeaderTimeout}, nil); err != nil {
		return err
	}
	h.ready.Store(true)
	served, forwarded := h.cfg.Routes()
	h.log.Info("hop running", slog.String("host", h.cfg.Host), slog.String("listen", h.cfg.Listen),
		slog.Any("serves", served), slog.Any("forwards", forwarded))
	g.Go(func() error {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, s := range servers {
			_ = s.Shutdown(sctx)
		}
		return nil
	})
	return g.Wait()
}
