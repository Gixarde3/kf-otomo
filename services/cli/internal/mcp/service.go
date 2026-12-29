package mcp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

// Service mode: the MCP server as a long-running network service for agents that cannot
// run a local process (compose profile `agent`, behind gateway_dev at /mcp).
//
// There is no static key and no token on the server. Each request carries the caller's own
// credential as its bearer, normally a service-account secret (otsa_...) and otherwise an
// ordinary access token, and the server acts as that caller and nobody else: it builds one
// session (a Server with its own client) per distinct bearer, exchanges a secret for
// short-lived access tokens with admin-auth, and makes every call to the environment with
// that token, so the edge, Config and every service judge the caller's real role and scope.
// A caller can never reach more through this service than through the CLI.
//
// What the service holds: a bounded table of sessions keyed by the SHA-256 of the bearer
// (the bearer itself lives only in the session's client, never in logs or in any key a
// log could print), evicted when idle. What it does not hold: any credential of its own.
//
// Abuse: the endpoint is unauthenticated until the first call proves the bearer, and a
// first call makes the service ask admin-auth who the bearer is, so new-session attempts
// are rate limited per client address, with failures charged extra, in front of
// admin-auth's own limiter. A bearer that is refused is never remembered, registered for
// redaction or echoed.

// ServiceOptions configure service mode.
type ServiceOptions struct {
	Options // Env, AllowWrites, Registry, Log, Now, PollInterval; Client is ignored
	// MaxSessions bounds the live sessions; the least recently used is evicted. Default 64.
	MaxSessions int
	// IdleTTL evicts a session unused this long. Default 30 minutes.
	IdleTTL time.Duration
	// FailBurst and FailEvery shape the per-address limiter on new-session attempts:
	// FailBurst attempts, refilling one per FailEvery. Defaults 10 and 6 seconds.
	FailBurst int
	FailEvery time.Duration
	// ForwardKey is the key admin-auth trusts (ADMIN_AUTH_TRUSTED_CLIENT_IP_KEY): with it
	// each exchange names the real caller, so admin-auth limits that caller and not this
	// service. Empty: exchanges are limited by this service's own address.
	ForwardKey string
	// AllowedOrigins lists the browser origins that may call /mcp. A request carrying an
	// Origin not in the list is refused (the MCP spec requires Origin validation); a
	// request with no Origin, which is how an agent calls, is not affected.
	AllowedOrigins []string
	// TrustedProxies are the networks whose X-Forwarded-For is believed (the admin
	// gateway). From any other peer the header is ignored and the socket address is used.
	TrustedProxies []*net.IPNet
}

// Gateway serves /mcp for many callers, one session each.
type Gateway struct {
	opt ServiceOptions
	ctx context.Context

	mu       sync.Mutex
	sessions map[[32]byte]*session
	fails    map[string]*failBucket
	createMu sync.Mutex
}

type session struct {
	srv    *Server
	cancel context.CancelFunc
	last   time.Time
}

type failBucket struct {
	tokens float64
	at     time.Time
}

// NewGateway builds the service; ctx bounds every session's background work.
func NewGateway(ctx context.Context, opt ServiceOptions) *Gateway {
	if opt.MaxSessions <= 0 {
		opt.MaxSessions = 64
	}
	if opt.IdleTTL <= 0 {
		opt.IdleTTL = 30 * time.Minute
	}
	if opt.FailBurst <= 0 {
		opt.FailBurst = 10
	}
	if opt.FailEvery <= 0 {
		opt.FailEvery = 6 * time.Second
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Log == nil {
		opt.Log = io.Discard
	}
	return &Gateway{opt: opt, ctx: ctx, sessions: map[[32]byte]*session{}, fails: map[string]*failBucket{}}
}

// Serve listens on addr (any interface: it is meant to sit behind gateway_dev inside a
// container network, never on a public address) until ctx ends.
func (g *Gateway) Serve(ctx context.Context, addr string, log io.Writer) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "otomo mcp: service mode on http://%s/mcp for environment %s; each caller sends its own service account secret as the bearer\n", ln.Addr(), g.opt.Env.Name)
	srv := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Handler is the /mcp endpoint, plus a bare /healthz for the compose healthcheck.
func (g *Gateway) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok\n")
			return
		case "/mcp":
		default:
			http.NotFound(w, r)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && !originAllowed(o, g.opt.AllowedOrigins) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		auth := r.Header.Get("Authorization")
		bearer := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if !strings.HasPrefix(auth, "Bearer ") || bearer == "" {
			g.unauthorized(w, "send Authorization: Bearer <service account secret>")
			return
		}
		// A bearer that is neither a service-account secret nor a token is refused here,
		// before anything is charged or sent: junk must cost the service nothing.
		if !plausibleBearer(bearer) {
			g.unauthorized(w, "the credential is not a service account secret or an access token")
			return
		}
		sess, status, msg := g.session(r.Context(), bearer, remoteIP(r, g.opt.TrustedProxies))
		if sess == nil {
			if status == http.StatusUnauthorized {
				g.unauthorized(w, msg)
				return
			}
			http.Error(w, msg, status)
			return
		}
		sess.srv.serveMCP(w, r)
	})
}

func (g *Gateway) unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, msg, http.StatusUnauthorized)
}

// remoteIP is the caller's address: gateway_dev replaces X-Forwarded-For with exactly the
// peer address on this route, so its first element is trustworthy behind it; without a
// proxy the header is absent and the socket address is used.
func remoteIP(r *http.Request, trusted []*net.IPNet) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if p := net.ParseIP(host); p != nil {
			for _, n := range trusted {
				if n.Contains(p) {
					if i := strings.IndexByte(xff, ','); i >= 0 {
						xff = xff[:i]
					}
					if q := net.ParseIP(strings.TrimSpace(xff)); q != nil {
						return q.String()
					}
				}
			}
		}
	}
	return host
}

var (
	secretShape = regexp.MustCompile(`^otsa_[0-9a-f]{32}_[A-Za-z0-9_-]{43}$`)
	jwtShape    = regexp.MustCompile(`^eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]+$`)
)

// plausibleBearer reports whether b has the shape of a service-account secret or a JWT.
func plausibleBearer(b string) bool { return secretShape.MatchString(b) || jwtShape.MatchString(b) }

func originAllowed(origin string, allowed []string) bool {
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(origin, "/")) {
			return true
		}
	}
	return false
}

// session returns the caller's session, creating it (and proving the bearer to
// admin-auth) when there is none. On failure it returns the HTTP status and a message
// that never contains the bearer.
func (g *Gateway) session(ctx context.Context, bearer, ip string) (*session, int, string) {
	key := sha256.Sum256([]byte(bearer))
	now := g.opt.Now()
	g.mu.Lock()
	g.evictIdle(now)
	if s, ok := g.sessions[key]; ok {
		s.last = now
		g.mu.Unlock()
		// A session whose credential has since been refused (revoked, expired) is dropped
		// so the next call starts clean and the caller is told.
		s.srv.refreshWhoami(ctx, false)
		if s.srv.authRefused() {
			g.drop(key)
			return nil, http.StatusUnauthorized, "the credential is no longer valid"
		}
		return s, 0, ""
	}
	if !g.takeFail(ip, now, false) {
		g.mu.Unlock()
		return nil, http.StatusTooManyRequests, "too many attempts; slow down"
	}
	g.mu.Unlock()

	g.createMu.Lock()
	defer g.createMu.Unlock()
	g.mu.Lock()
	if s, ok := g.sessions[key]; ok { // another request created it while this one waited
		s.last = now
		g.mu.Unlock()
		return s, 0, ""
	}
	g.mu.Unlock()

	ts := otomo.TokenSource{Token: bearer, From: "bearer"}
	if strings.HasPrefix(bearer, otomo.ServiceSecretPrefix) {
		ts = otomo.TokenSource{ServiceSecret: bearer, From: "bearer"}
	}
	sctx, cancel := context.WithCancel(g.ctx)
	opt := g.opt.Options
	opt.Client = otomo.NewClient(g.opt.Env, ts)
	opt.Client.ForwardIP, opt.Client.ForwardKey = ip, g.opt.ForwardKey
	srv := New(sctx, opt)
	if srv.authRefused() || srv.Role() == "" {
		cancel()
		g.mu.Lock()
		g.takeFail(ip, now, true) // the refusal costs extra: a guesser pays for each miss
		g.mu.Unlock()
		return nil, http.StatusUnauthorized, "the credential was refused"
	}
	// Proven: only now is the bearer worth redacting, and only now does it cost a session.
	otomo.RegisterSecret(bearer)
	srv.SetRunContext(sctx)
	srv.onRefused = func() { g.drop(key) }
	s := &session{srv: srv, cancel: cancel, last: now}
	g.mu.Lock()
	for len(g.sessions) >= g.opt.MaxSessions {
		g.evictOldest()
	}
	g.sessions[key] = s
	g.mu.Unlock()
	srv.logf("session opened for %s (role %s)", g.opt.Env.Name, srv.Role())
	return s, 0, ""
}

func (g *Gateway) drop(key [32]byte) {
	g.mu.Lock()
	if s, ok := g.sessions[key]; ok {
		s.cancel()
		delete(g.sessions, key)
	}
	g.mu.Unlock()
}

func (g *Gateway) evictIdle(now time.Time) {
	for k, s := range g.sessions {
		if now.Sub(s.last) > g.opt.IdleTTL {
			s.cancel()
			delete(g.sessions, k)
		}
	}
}

func (g *Gateway) evictOldest() {
	var oldest [32]byte
	var at time.Time
	first := true
	for k, s := range g.sessions {
		if first || s.last.Before(at) {
			oldest, at, first = k, s.last, false
		}
	}
	if !first {
		g.sessions[oldest].cancel()
		delete(g.sessions, oldest)
	}
}

// takeFail charges the per-address bucket: one token per new-session attempt, and four
// more when the attempt fails. It reports whether the attempt may proceed. g.mu is held.
func (g *Gateway) takeFail(ip string, now time.Time, failed bool) bool {
	b := g.fails[ip]
	if b == nil {
		if len(g.fails) >= 10000 {
			g.fails = map[string]*failBucket{}
		}
		b = &failBucket{tokens: float64(g.opt.FailBurst), at: now}
		g.fails[ip] = b
	}
	if el := now.Sub(b.at).Seconds(); el > 0 {
		b.tokens += el / g.opt.FailEvery.Seconds()
		if b.tokens > float64(g.opt.FailBurst) {
			b.tokens = float64(g.opt.FailBurst)
		}
		b.at = now
	}
	cost := 1.0
	if failed {
		cost = 4
	}
	if !failed && b.tokens < cost {
		return false
	}
	b.tokens -= cost
	return true
}

// authRefused reports whether admin-auth refused the credential (as opposed to being
// unreachable, which says nothing about the credential).
func (s *Server) authRefused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.whoErr != nil && s.whoErr.ExitCode == otomo.ExitAuth
}
