package envrelay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/apierr"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

const (
	// RefreshCookie is the cookie admin-auth sets. Every environment's admin-auth uses
	// this one name, so two of them would overwrite each other in a browser.
	RefreshCookie = "__Host-otomo_refresh"
	// refreshCookiePrefix starts the per-environment name the relay hands the browser:
	// RefreshCookie + "_" + environment name. The __Host- rules still hold (Secure, no
	// Domain, Path=/), so the name stays host-bound.
	refreshCookiePrefix = RefreshCookie + "_"

	// HeaderVia carries the id of every relay a request has passed through, so a request
	// that arrives back at the relay that sent it is refused (loop guard). Each relay
	// appends its id to the list it received, so a loop through further environments is
	// caught as well as a direct one.
	HeaderVia = "X-Otomo-Relay-Via"

	// maxViaHops bounds the ids carried forward, so a header a client fills cannot grow
	// down a chain of relays. A real chain is two or three environments long.
	maxViaHops = 16

	dialTimeout = 5 * time.Second
)

// Error codes the relay answers with. The admin UI keys its messages off these.
const (
	CodeUnknownEnvironment = "unknown_environment"
	CodeUnreachable        = "env_unreachable"
	CodeTimeout            = "env_timeout"
	CodeTooLarge           = "env_response_too_large"
	CodeLoop               = "relay_loop"
)

// Relay forwards staff requests to the remote gateway_dev of a named environment.
type Relay struct {
	reg     *Registry
	routes  *routeSet
	id      string
	proxies map[string]*envProxy
}

type envProxy struct {
	plain  *httputil.ReverseProxy
	stream *httputil.ReverseProxy
}

// reqInfo is what the proxy callbacks need to know about the request in flight.
type reqInfo struct {
	env      *Environment
	route    router.Route
	stripped string
	peer     string
}

type infoKey struct{}

// New builds a relay for the registry's remote environments. routes is the gateway's own
// route table (router.BuildRoutes plus router.LocalRoutes): the relay forwards a path
// only if the remote would serve it as an admin-auth or staff route, and takes the body
// cap, streaming and cookie behaviour from the same row.
//
// The relay's loop-guard id is the local environment's name (Registry.Self.Name: the
// environments file's local.name, or else GATEWAY_DEV_ENVIRONMENT), not a per-process
// random value: every copy of one environment's gateway_dev then shares it, so a request
// relayed by one copy and arriving at a sibling copy is recognised as a loop
// (design/38-replica-audit.md). Remote names are distinct from the local one, so no real
// hop carries it. A registry with no name falls back to a random id, as before.
func New(reg *Registry, routes []router.Route) *Relay {
	id := reg.Self.Name
	if id == "" {
		var idb [8]byte
		_, _ = rand.Read(idb[:])
		id = hex.EncodeToString(idb[:])
	}
	rl := &Relay{
		reg:     reg,
		routes:  newRouteSet(routes),
		id:      id,
		proxies: map[string]*envProxy{},
	}
	for _, env := range reg.Remotes {
		rl.proxies[env.Name] = rl.buildProxy(env)
	}
	return rl
}

// ID is this environment's relay id, as stamped on forwarded requests.
func (rl *Relay) ID() string { return rl.id }

func (rl *Relay) buildProxy(env *Environment) *envProxy {
	p := &httputil.ReverseProxy{
		Rewrite:        rl.rewrite,
		ModifyResponse: rl.modifyResponse,
		ErrorHandler:   rl.errorHandler,
		Transport: &http.Transport{
			// The upstream is named by the registry and by nothing else, so the process
			// environment's proxy settings have no business redirecting staff tokens.
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: dialTimeout}).DialContext,
			ResponseHeaderTimeout: env.Timeout,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
		},
	}
	s := *p
	s.FlushInterval = -1
	return &envProxy{plain: p, stream: &s}
}

// Handler serves both relay patterns; the mux has set the {env} path value.
func (rl *Relay) Handler() http.Handler {
	return http.HandlerFunc(rl.serve)
}

func (rl *Relay) serve(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("env")
	env, ok := rl.reg.Lookup(name)
	if !ok {
		hint := "Ask which environments this server can reach: GET /api/admin/environments."
		if name == rl.reg.Self.Name {
			hint = "That is the environment you are already connected to. Leave the /env/" + name + " prefix out."
		}
		writeError(w, r, http.StatusNotFound, CodeUnknownEnvironment,
			"No environment is registered under that name.", hint, nil)
		return
	}

	stripped := strings.TrimPrefix(r.URL.Path, "/env/"+name)
	if clean := path.Clean(stripped); stripped != clean && stripped != clean+"/" {
		writeError(w, r, http.StatusBadRequest, "bad_path", "The path is not in its simplest form.", "", nil)
		return
	}
	route, ok := rl.routes.find(r.Method, stripped)
	if !ok {
		writeError(w, r, http.StatusNotFound, "not_found", "The requested path does not exist.", "", nil)
		return
	}

	limit := route.MaxBody
	if limit == 0 {
		limit = router.DefaultMaxBody
	}
	if r.Body != nil && r.Body != http.NoBody {
		if r.ContentLength > limit {
			writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
				"The request body is larger than this route accepts.", "", nil)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}

	rc := http.NewResponseController(w)
	switch {
	case route.Upload:
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Time{})
	case route.Stream:
		_ = rc.SetWriteDeadline(time.Time{})
	default:
		ctx, cancel := context.WithTimeout(r.Context(), env.Timeout)
		defer cancel()
		r = r.WithContext(ctx)
	}

	info := &reqInfo{env: env, route: route, stripped: stripped, peer: r.RemoteAddr}
	r = r.WithContext(context.WithValue(r.Context(), infoKey{}, info))

	px := rl.proxies[name]
	if route.Stream {
		px.stream.ServeHTTP(w, r)
		return
	}
	px.plain.ServeHTTP(w, r)
}

func (rl *Relay) rewrite(pr *httputil.ProxyRequest) {
	info := pr.In.Context().Value(infoKey{}).(*reqInfo)

	pr.Out.URL.Path = info.stripped
	pr.Out.URL.RawPath = ""
	pr.SetURL(info.env.Upstream)
	// SetURL keeps the incoming Host unless told otherwise; the upstream must see its own.
	pr.Out.Host = info.env.Upstream.Host
	// Drops what the client claimed about itself and records the peer it really is.
	pr.SetXForwarded()

	h := pr.Out.Header
	// The caller's Authorization is the one thing the remote needs and is forwarded as
	// is. Everything that names a hop or an identity this process is the authority on
	// is replaced.
	h.Del("Forwarded")
	h.Del("X-Real-Ip")
	h.Del("X-Otomo-Actor-Id")
	h.Del("Cookie")
	h.Set("X-Request-Id", apierr.RequestIDFrom(pr.In.Context()))
	h.Set(HeaderVia, rl.via(pr.In.Header))

	if info.route.ForwardCookies {
		// Only this environment's own refresh cookie, under the name its admin-auth
		// knows. The other environment's cookie and any foreign parent-domain cookie
		// stop here.
		if c, err := pr.In.Cookie(refreshCookiePrefix + info.env.Name); err == nil && c.Value != "" {
			h.Set("Cookie", (&http.Cookie{Name: RefreshCookie, Value: c.Value}).String())
		}
	}
}

func (rl *Relay) modifyResponse(resp *http.Response) error {
	info := resp.Request.Context().Value(infoKey{}).(*reqInfo)
	name := info.env.Name

	h := resp.Header
	// Upstream internals: which server software, and which relay path it was reached by.
	h.Del("Server")
	h.Del("X-Powered-By")
	h.Del("Via")
	h.Del(HeaderVia)

	// Cookies: the refresh cookie, renamed per environment, and nothing else. Anything
	// else the remote sets would land on this origin and could shadow a local cookie.
	set := h.Values("Set-Cookie")
	h.Del("Set-Cookie")
	for _, v := range set {
		c, err := http.ParseSetCookie(v)
		if err != nil || c.Name != RefreshCookie {
			continue
		}
		c.Name = refreshCookiePrefix + name
		// __Host- requires exactly these two; a Domain from the remote would also make
		// the browser reject the renamed cookie.
		c.Path = "/"
		c.Domain = ""
		h.Add("Set-Cookie", c.String())
	}

	// A redirect must stay inside the environment it came from: a bare "/api/admin/x"
	// from the remote would otherwise land on this gateway's own route of that name.
	for _, key := range []string{"Location", "Content-Location"} {
		if v := h.Get(key); v != "" {
			if fixed, ok := rl.relocate(v, info.env); ok {
				h.Set(key, fixed)
			} else {
				h.Del(key)
			}
		}
	}

	if !info.route.Stream {
		limit := info.env.MaxResponseBytes
		if resp.ContentLength > limit {
			return errTooLarge
		}
		resp.Body = &capBody{rc: resp.Body, left: limit}
	}
	return nil
}

// relocate rewrites a redirect target onto this gateway's relay path for env, or reports
// that it cannot (a foreign host), in which case the header is dropped.
func (rl *Relay) relocate(loc string, env *Environment) (string, bool) {
	u, err := url.Parse(loc)
	if err != nil {
		return "", false
	}
	if u.IsAbs() || u.Host != "" {
		if !strings.EqualFold(u.Host, env.Upstream.Host) {
			return "", false
		}
		u.Scheme, u.Host, u.User = "", "", nil
	}
	if !strings.HasPrefix(u.Path, "/") {
		// A relative reference resolves against the request URL, which already carries
		// the /env/<name> prefix.
		return u.String(), true
	}
	u.Path = "/env/" + env.Name + u.Path
	u.RawPath = ""
	return u.String(), true
}

var (
	errTooLarge = errors.New("response too large")
)

// capBody ends a response that outgrows the environment's cap.
type capBody struct {
	rc   io.ReadCloser
	left int64
}

func (b *capBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errTooLarge
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	return n, err
}

func (b *capBody) Close() error { return b.rc.Close() }

func (rl *Relay) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	info, _ := r.Context().Value(infoKey{}).(*reqInfo)
	envName := ""
	if info != nil {
		envName = info.env.Name
	}
	details := map[string]string{"environment": envName}

	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe):
		writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
			"The request body is larger than this route accepts.", "", nil)
	case errors.Is(err, errTooLarge):
		writeError(w, r, http.StatusBadGateway, CodeTooLarge,
			"The answer from that environment was larger than the relay allows.", "", details)
	case errors.Is(r.Context().Err(), context.Canceled):
		// The caller went away; nobody is left to answer.
	case errors.Is(err, context.DeadlineExceeded) || isHeaderTimeout(err):
		slog.WarnContext(r.Context(), "environment relay: upstream timed out",
			"environment", envName, "request_id", apierr.RequestIDFrom(r.Context()))
		writeError(w, r, http.StatusGatewayTimeout, CodeTimeout,
			"That environment did not answer in time.",
			"It may be busy. Try again in a moment.", details)
	default:
		// The error text can name the upstream address; it goes to the log, not the caller.
		slog.WarnContext(r.Context(), "environment relay: upstream unreachable",
			"environment", envName, "request_id", apierr.RequestIDFrom(r.Context()), "err", err.Error())
		writeError(w, r, http.StatusBadGateway, CodeUnreachable,
			"That environment cannot be reached right now.",
			"Check that the tunnel to it is running, then try again.", details)
	}
}

func isHeaderTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout() && strings.Contains(err.Error(), "awaiting response headers")
}

// via is the HeaderVia value to forward: the ids the request arrived with, the last
// maxViaHops-1 of them, then this relay's own. A request reaching here has passed
// GuardLoops, so its own id is not among them.
func (rl *Relay) via(in http.Header) string {
	var ids []string
	for _, v := range in.Values(HeaderVia) {
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) > maxViaHops-1 {
		ids = ids[len(ids)-(maxViaHops-1):]
	}
	return strings.Join(append(ids, rl.id), ", ")
}

// GuardLoops refuses any request that has already passed through this relay. It wraps
// every route, not just the relay's: a registry entry that resolves back to this very
// process arrives on an ordinary route.
func (rl *Relay) GuardLoops(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, v := range r.Header.Values(HeaderVia) {
			for _, id := range strings.Split(v, ",") {
				if strings.TrimSpace(id) == rl.id {
					writeError(w, r, http.StatusLoopDetected, CodeLoop,
						"This request was already relayed by this server.",
						"An environment in the registry points back at this server. Fix its upstream address.", nil)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// StripEnvironmentCookies removes the per-environment refresh cookies from a request that
// is served locally. They belong to remote environments' sessions, and the local
// admin-auth has no use for them.
func StripEnvironmentCookies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			cookies := r.Cookies()
			r.Header.Del("Cookie")
			for _, c := range cookies {
				if strings.HasPrefix(c.Name, refreshCookiePrefix) {
					continue
				}
				r.AddCookie(c)
			}
		}
		next.ServeHTTP(w, r)
	})
}

type errBody struct {
	Error errDetail `json:"error"`
}

type errDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Hint      string `json:"hint,omitempty"`
	RequestID string `json:"request_id"`
	Details   any    `json:"details,omitempty"`
}

// writeError is the COM-5 envelope with a hint, which the shared apierr writer has no
// field for.
func writeError(w http.ResponseWriter, r *http.Request, status int, code, message, hint string, details any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errBody{Error: errDetail{
		Code: code, Message: message, Hint: hint,
		RequestID: apierr.RequestIDFrom(r.Context()), Details: details,
	}})
}

// routeSet answers "which row of the route table would the remote use for this
// request", with the real ServeMux, so the relay inherits the table's specificity rules
// instead of re-implementing them.
type routeSet struct {
	mux   *http.ServeMux
	byPat map[string]router.Route
}

func newRouteSet(routes []router.Route) *routeSet {
	rs := &routeSet{mux: http.NewServeMux(), byPat: map[string]router.Route{}}
	for _, r := range routes {
		// Only what a remote serves to a staff client: the staff routes and admin-auth's
		// own. The remote's static admin UI and its catch-all are never relayed.
		relayable := r.Group == router.GroupStaff || r.Pattern == "/admin-auth/"
		if !relayable {
			continue
		}
		rs.byPat[r.MuxPattern()] = r
		rs.mux.Handle(r.MuxPattern(), http.NotFoundHandler())
	}
	return rs
}

func (rs *routeSet) find(method, p string) (router.Route, bool) {
	req := &http.Request{Method: method, URL: &url.URL{Path: p}, Host: "relay.invalid", Header: http.Header{}}
	_, pattern := rs.mux.Handler(req)
	if pattern == "" {
		return router.Route{}, false
	}
	r, ok := rs.byPat[pattern]
	return r, ok
}
