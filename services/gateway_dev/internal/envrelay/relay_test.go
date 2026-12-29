package envrelay

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/obslog"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

func testRegistry(envs ...*Environment) *Registry {
	reg := &Registry{Self: Self{Name: "production", Kind: KindProduction, Label: "Live game"}, byName: map[string]*Environment{}}
	for _, e := range envs {
		reg.Remotes = append(reg.Remotes, e)
		reg.byName[e.Name] = e
	}
	return reg
}

func testEnv(t *testing.T, name, upstream string) *Environment {
	t.Helper()
	u, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	return &Environment{Name: name, Label: name, Kind: KindStaging, Upstream: u,
		Timeout: 5 * time.Second, MaxResponseBytes: 1 << 20}
}

func relayRoutes() []router.Route {
	return append(router.BuildRoutes(), router.LocalRoutes()...)
}

// harness serves the relay the way gateway_dev mounts it, with a request id and the loop
// guard, in front of `upstream`.
type harness struct {
	relay *Relay
	srv   *httptest.Server
	up    *httptest.Server
	hits  atomic.Int64
}

func newHarness(t *testing.T, upstream http.HandlerFunc, tweak func(*Environment)) *harness {
	t.Helper()
	h := &harness{}
	h.up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.hits.Add(1)
		upstream(w, r)
	}))
	t.Cleanup(h.up.Close)
	env := testEnv(t, "staging", h.up.URL)
	if tweak != nil {
		tweak(env)
	}
	h.relay = New(testRegistry(env), relayRoutes())
	mux := http.NewServeMux()
	mux.Handle(router.RelayAdminAuthPattern, h.relay.GuardLoops(h.relay.Handler()))
	mux.Handle(router.RelayAdminAPIPattern, h.relay.GuardLoops(h.relay.Handler()))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "local 404")
	}))
	h.srv = httptest.NewServer(obslog.RequestIDMiddleware(mux))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) do(t *testing.T, method, path string, body io.Reader, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, h.srv.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

type errEnvelope struct {
	Error struct {
		Code, Message, Hint string
		Details             map[string]string
	}
}

func readErr(t *testing.T, resp *http.Response) errEnvelope {
	t.Helper()
	var e errEnvelope
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &e); err != nil {
		t.Fatalf("body is not the error envelope: %q", b)
	}
	return e
}

func TestPathRewriteAndAuthorization(t *testing.T) {
	var gotPath, gotQuery, gotAuth, gotMethod, gotBody, gotHost string
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotAuth, gotMethod, gotHost = r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Method, r.Host
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}, nil)

	cases := []struct{ path, want string }{
		{"/env/staging/api/admin/dashboard/overview?window=1h", "/api/admin/dashboard/overview"},
		{"/env/staging/api/admin/config/namespaces/units/archive", "/api/admin/config/namespaces/units/archive"},
		{"/env/staging/admin-auth/login", "/admin-auth/login"},
		{"/env/staging/api/admin/users", "/api/admin/users"},
	}
	for _, tc := range cases {
		resp := h.do(t, http.MethodPost, tc.path, strings.NewReader(`{"a":1}`), map[string]string{"Authorization": "Bearer staging-token"})
		if resp.StatusCode != 200 {
			t.Fatalf("%s: status %d", tc.path, resp.StatusCode)
		}
		if gotPath != tc.want {
			t.Errorf("%s: upstream path %q, want %q", tc.path, gotPath, tc.want)
		}
		if gotAuth != "Bearer staging-token" || gotMethod != "POST" || gotBody != `{"a":1}` {
			t.Errorf("%s: auth=%q method=%q body=%q", tc.path, gotAuth, gotMethod, gotBody)
		}
		if gotHost != strings.TrimPrefix(h.up.URL, "http://") {
			t.Errorf("%s: upstream saw Host %q", tc.path, gotHost)
		}
	}
	if resp := h.do(t, http.MethodGet, "/env/staging/api/admin/env", nil, nil); resp.StatusCode != 200 || gotPath != "/api/admin/env" {
		t.Errorf("self route: status %d, upstream path %q", resp.StatusCode, gotPath)
	}
	h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/overview?window=1h&x=%20y", nil, nil)
	if gotQuery != "window=1h&x=%20y" {
		t.Errorf("query = %q", gotQuery)
	}
}

func TestHeaderHygiene(t *testing.T) {
	var seen http.Header
	var seenHost string
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		seen, seenHost = r.Header.Clone(), r.Host
		w.Header().Set("Server", "nginx/1.2.3")
		w.Header().Set("X-Powered-By", "secret")
		w.Header().Set("Via", "1.1 internal-proxy")
		w.Header().Set(HeaderVia, "abc")
		w.Header().Set("Connection", "X-Hop")
		w.Header().Set("X-Hop", "1")
		w.Header().Set("Keep-Alive", "timeout=5")
		_, _ = io.WriteString(w, "{}")
	}, nil)
	resp := h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/overview", nil, map[string]string{
		"Authorization":    "Bearer t",
		"X-Forwarded-For":  "6.6.6.6",
		"X-Forwarded-Host": "evil.example",
		"Forwarded":        "for=6.6.6.6",
		"X-Real-Ip":        "6.6.6.6",
		"X-Otomo-Actor-Id": "root",
		HeaderVia:          "forged",
		"Connection":       "X-Client-Hop",
		"X-Client-Hop":     "1",
		"Cookie":           "__Host-otomo_refresh_staging=r; other=1",
		"X-Request-Id":     "client-req-0001",
	})

	if got := seen.Get("X-Forwarded-For"); got != "127.0.0.1" {
		t.Errorf("X-Forwarded-For = %q, want the real peer only", got)
	}
	for _, k := range []string{"Forwarded", "X-Real-Ip", "X-Otomo-Actor-Id", "X-Client-Hop", "Cookie"} {
		if v := seen.Get(k); v != "" {
			t.Errorf("upstream received %s: %q", k, v)
		}
	}
	if seen.Get("X-Forwarded-Host") == "evil.example" {
		t.Error("client-supplied X-Forwarded-Host reached the upstream")
	}
	if seen.Get("X-Forwarded-Proto") != "http" {
		t.Errorf("X-Forwarded-Proto = %q", seen.Get("X-Forwarded-Proto"))
	}
	// The relay appends to the list it received rather than replacing it, so a loop
	// through further environments is still caught; a forged id only gets the request
	// refused by a relay of that name.
	if got := seen.Get(HeaderVia); got != "forged, "+h.relay.ID() {
		t.Errorf("Via = %q, want the received ids then this relay's id", got)
	}
	if seen.Get("X-Request-Id") != "client-req-0001" || resp.Header.Get("X-Request-Id") != "client-req-0001" {
		t.Errorf("request id not propagated: up=%q resp=%q", seen.Get("X-Request-Id"), resp.Header.Get("X-Request-Id"))
	}
	if seenHost == "" || seenHost == h.srv.Listener.Addr().String() {
		t.Errorf("upstream saw Host %q", seenHost)
	}
	for _, k := range []string{"Server", "X-Powered-By", "Via", HeaderVia, "X-Hop", "Keep-Alive"} {
		if v := resp.Header.Get(k); v != "" {
			t.Errorf("response leaked %s: %q", k, v)
		}
	}
}

func TestRequestIDGeneratedWhenAbsent(t *testing.T) {
	var id string
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) { id = r.Header.Get("X-Request-Id") }, nil)
	resp := h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/x", nil, nil)
	if id == "" || id != resp.Header.Get("X-Request-Id") {
		t.Errorf("upstream id %q, response id %q", id, resp.Header.Get("X-Request-Id"))
	}
}

func TestCookiesRewrittenBothWays(t *testing.T) {
	var upstreamCookie string
	var upstreamCookies int
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamCookie = r.Header.Get("Cookie")
		upstreamCookies = len(r.Header.Values("Cookie"))
		http.SetCookie(w, &http.Cookie{Name: RefreshCookie, Value: "new-refresh", Path: "/", Domain: "evil.example", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 3600})
		http.SetCookie(w, &http.Cookie{Name: "tracking", Value: "x", Path: "/"})
		_, _ = io.WriteString(w, "{}")
	}, nil)

	// Inbound: the browser holds both environments' cookies, a local one and a foreign
	// parent-domain one; only staging's goes up, under the name its admin-auth reads.
	cookie := "__Host-otomo_refresh=LOCAL; __Host-otomo_refresh_staging=STAGING; __Host-otomo_refresh_production=PROD; _ga=1"
	resp := h.do(t, http.MethodPost, "/env/staging/admin-auth/refresh", nil, map[string]string{"Cookie": cookie})
	if upstreamCookie != "__Host-otomo_refresh=STAGING" || upstreamCookies != 1 {
		t.Errorf("upstream Cookie = %q (%d headers), want only the renamed staging cookie", upstreamCookie, upstreamCookies)
	}

	// Outbound: renamed, attributes kept, Domain dropped, foreign cookie dropped.
	set := resp.Header.Values("Set-Cookie")
	if len(set) != 1 {
		t.Fatalf("Set-Cookie = %q, want exactly the refresh cookie", set)
	}
	c, err := http.ParseSetCookie(set[0])
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "__Host-otomo_refresh_staging" || c.Value != "new-refresh" || c.Path != "/" || c.Domain != "" ||
		!c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.MaxAge != 3600 {
		t.Errorf("rewritten cookie = %+v (%s)", c, set[0])
	}
}

func TestCookiesDroppedOnRoutesThatDoNotForwardThem(t *testing.T) {
	var upstreamCookie string
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) { upstreamCookie = r.Header.Get("Cookie") }, nil)
	h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/overview", nil,
		map[string]string{"Cookie": "__Host-otomo_refresh_staging=STAGING"})
	if upstreamCookie != "" {
		t.Errorf("a cookie reached a route that does not take cookies: %q", upstreamCookie)
	}
	// /api/admin/users is served by admin-auth and does take them.
	h.do(t, http.MethodGet, "/env/staging/api/admin/users", nil,
		map[string]string{"Cookie": "__Host-otomo_refresh_staging=STAGING"})
	if upstreamCookie != "__Host-otomo_refresh=STAGING" {
		t.Errorf("users route Cookie = %q", upstreamCookie)
	}
}

func TestStripEnvironmentCookies(t *testing.T) {
	var got string
	h := StripEnvironmentCookies(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Get("Cookie") }))
	req := httptest.NewRequest("GET", "/admin-auth/refresh", nil)
	req.Header.Set("Cookie", "__Host-otomo_refresh=LOCAL; __Host-otomo_refresh_staging=S; _ga=1")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got != "__Host-otomo_refresh=LOCAL; _ga=1" {
		t.Errorf("Cookie = %q", got)
	}
}

func TestStreamingPassesThroughUnbuffered(t *testing.T) {
	release := make(chan struct{})
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: two\n\n")
	}, func(e *Environment) {
		e.MaxResponseBytes = 1 << 10 // a stream is not held to the response cap
		e.Timeout = 300 * time.Millisecond
	})
	resp := h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/logs/tail", nil, nil)
	br := bufio.NewReader(resp.Body)
	line := make(chan string, 1)
	go func() { l, _ := br.ReadString('\n'); line <- l }()
	select {
	case l := <-line:
		if l != "data: one\n" {
			t.Fatalf("first line = %q", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first event was buffered until the stream ended")
	}
	// Outlive the per-environment timeout: a stream is bounded by its caller, not by it.
	time.Sleep(400 * time.Millisecond)
	close(release)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), "data: two") {
		t.Errorf("rest = %q", rest)
	}
}

func TestTimeoutIs504JSON(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
		}
	}, func(e *Environment) { e.Timeout = 200 * time.Millisecond })
	resp := h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/slow", nil, nil)
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	e := readErr(t, resp)
	if e.Error.Code != CodeTimeout || e.Error.Hint == "" || e.Error.Details["environment"] != "staging" {
		t.Errorf("envelope = %+v", e)
	}
}

func TestUnknownEnvironmentIs404(t *testing.T) {
	h := newHarness(t, func(http.ResponseWriter, *http.Request) {}, nil)
	for _, name := range []string{"nope", "STAGING", "127.0.0.1:9", "%2e%2e"} {
		resp := h.do(t, http.MethodGet, "/env/"+name+"/api/admin/dashboard/x", nil, nil)
		if resp.StatusCode != 404 && resp.StatusCode != 400 {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
	}
	resp := h.do(t, http.MethodGet, "/env/nope/api/admin/dashboard/x", nil, nil)
	if e := readErr(t, resp); resp.StatusCode != 404 || e.Error.Code != CodeUnknownEnvironment {
		t.Errorf("unknown: %d %+v", resp.StatusCode, e)
	}
	// The local environment is addressed without a prefix.
	resp = h.do(t, http.MethodGet, "/env/production/api/admin/dashboard/x", nil, nil)
	if e := readErr(t, resp); resp.StatusCode != 404 || e.Error.Code != CodeUnknownEnvironment || !strings.Contains(e.Error.Hint, "prefix") {
		t.Errorf("local name: %d %+v", resp.StatusCode, e)
	}
	if h.hits.Load() != 0 {
		t.Errorf("%d requests reached the upstream", h.hits.Load())
	}
}

func TestOnlyAdminRoutesAreRelayed(t *testing.T) {
	h := newHarness(t, func(http.ResponseWriter, *http.Request) {}, nil)
	for _, p := range []string{
		"/env/staging/admin/",                         // the remote's static UI
		"/env/staging/admin/index.html",               // ditto
		"/env/staging/api/player/session/me",          // never a staff route
		"/env/staging/",                               // nothing
		"/env/staging/metrics",                        // internal
		"/env/staging/api/admin/nonexistent",          // no row in the table
		"/env/staging/api/admin/../../admin-auth/x",   // traversal, redirected or refused
		"/env/staging/api/admin/%2e%2e/%2e%2e/secret", // encoded traversal
		"/env/staging/env/staging/api/admin/dashboard/x",
	} {
		resp := h.do(t, http.MethodGet, p, nil, nil)
		if resp.StatusCode == 200 {
			t.Errorf("%s: relayed", p)
		}
	}
	if h.hits.Load() != 0 {
		t.Errorf("%d of those reached the upstream", h.hits.Load())
	}
}

func TestLoopIsRefused(t *testing.T) {
	// An environment whose upstream is this very server: the second pass carries the
	// relay's own id and is refused instead of being served locally.
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	relay := New(testRegistry(testEnv(t, "loop", srv.URL)), relayRoutes())
	mux.Handle(router.RelayAdminAPIPattern, relay.GuardLoops(relay.Handler()))
	mux.Handle("/", relay.GuardLoops(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "served locally")
	})))
	resp, err := http.Get(srv.URL + "/env/loop/api/admin/dashboard/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusLoopDetected {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body %q, want 508", resp.StatusCode, b)
	}
	if e := readErr(t, resp); e.Error.Code != CodeLoop {
		t.Errorf("code = %q", e.Error.Code)
	}
}

// relayServer is one gateway_dev copy of environment self: the relay and its loop guard in
// front of every route, relaying to remotes. Its handler is set later, so a remote can
// point at a server that does not exist yet.
func relayServer(t *testing.T, self string, remotes ...*Environment) (*Relay, *httptest.Server) {
	t.Helper()
	reg := testRegistry(remotes...)
	reg.Self.Name = self
	relay := New(reg, relayRoutes())
	mux := http.NewServeMux()
	mux.Handle(router.RelayAdminAPIPattern, relay.GuardLoops(relay.Handler()))
	mux.Handle("/", relay.GuardLoops(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "served locally by "+self)
	})))
	srv := httptest.NewServer(obslog.RequestIDMiddleware(mux))
	t.Cleanup(srv.Close)
	return relay, srv
}

// TestLoopThroughASiblingCopyIsRefused: two copies of one environment's gateway_dev share
// its relay id, so a registry entry that points at a sibling copy (rather than at this
// very process) is refused as a loop too. With a random id per process the sibling did
// not recognise it and served the request (design/38-replica-audit.md).
func TestLoopThroughASiblingCopyIsRefused(t *testing.T) {
	_, sibling := relayServer(t, "production")
	_, srv := relayServer(t, "production", testEnv(t, "mirror", sibling.URL))
	resp, err := http.Get(srv.URL + "/env/mirror/api/admin/dashboard/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusLoopDetected {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body %q, want 508", resp.StatusCode, b)
	}
}

// TestRelayToAnotherEnvironmentIsServed: the shared id refuses only a request that comes
// back to its own environment; one hop to an environment of another name is served.
func TestRelayToAnotherEnvironmentIsServed(t *testing.T) {
	_, staging := relayServer(t, "staging")
	_, prod := relayServer(t, "production", testEnv(t, "staging", staging.URL))
	resp, err := http.Get(prod.URL + "/env/staging/api/admin/dashboard/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(b) != "served locally by staging" {
		t.Fatalf("one hop answered %d %q, want staging's local answer", resp.StatusCode, b)
	}
}

func TestRequestBodyLimits(t *testing.T) {
	var got int64
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		got = n
	}, nil)

	big := strings.NewReader(strings.Repeat("x", router.DefaultMaxBody+1))
	resp := h.do(t, http.MethodPost, "/env/staging/api/admin/dashboard/x", big, nil)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || readErr(t, resp).Error.Code != "body_too_large" {
		t.Errorf("1 MiB+1 on a default route: %d", resp.StatusCode)
	}
	if h.hits.Load() != 0 {
		t.Errorf("a declared oversize body reached the upstream")
	}
	// Chunked: no Content-Length to check up front.
	chunked, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/env/staging/api/admin/dashboard/x",
		io.NopCloser(strings.NewReader(strings.Repeat("x", router.DefaultMaxBody+10))))
	cr, err := http.DefaultClient.Do(chunked)
	if err != nil {
		t.Fatal(err)
	}
	defer cr.Body.Close()
	if cr.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("chunked oversize: %d", cr.StatusCode)
	}

	// The pack upload row allows far more, exactly as on the remote.
	resp = h.do(t, http.MethodPost, "/env/staging/api/admin/config/packs", strings.NewReader(strings.Repeat("x", 3<<20)), nil)
	if resp.StatusCode != 200 || got != 3<<20 {
		t.Errorf("3 MiB pack upload: %d, upstream read %d", resp.StatusCode, got)
	}
	got = 0
	resp = h.do(t, http.MethodPost, "/env/staging/api/admin/config/assets", strings.NewReader(strings.Repeat("x", 3<<20)), nil)
	if resp.StatusCode != 200 || got != 3<<20 {
		t.Errorf("3 MiB asset upload: %d, upstream read %d", resp.StatusCode, got)
	}
}

func TestResponseLimit(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/admin/dashboard/known" {
			w.Header().Set("Content-Length", "5000")
			_, _ = io.WriteString(w, strings.Repeat("x", 5000))
			return
		}
		// Unknown length: chunked.
		for i := 0; i < 20; i++ {
			_, _ = io.WriteString(w, strings.Repeat("y", 500))
			w.(http.Flusher).Flush()
		}
	}, func(e *Environment) { e.MaxResponseBytes = 2000 })

	resp := h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/known", nil, nil)
	if resp.StatusCode != http.StatusBadGateway || readErr(t, resp).Error.Code != CodeTooLarge {
		t.Errorf("declared oversize: %d", resp.StatusCode)
	}
	resp = h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/chunked", nil, nil)
	b, err := io.ReadAll(resp.Body)
	if len(b) > 2000 {
		t.Errorf("read %d bytes past the cap", len(b))
	}
	if err == nil && len(b) == 10000 {
		t.Error("undeclared oversize was passed whole")
	}
}

func TestUpstreamDownIs502JSONWithoutInternals(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	addr := dead.URL
	dead.Close()
	relay := New(testRegistry(testEnv(t, "staging", addr)), relayRoutes())
	mux := http.NewServeMux()
	mux.Handle(router.RelayAdminAPIPattern, relay.Handler())
	srv := httptest.NewServer(obslog.RequestIDMiddleware(mux))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/env/staging/api/admin/dashboard/overview")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("status %d type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var e errEnvelope
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	if e.Error.Code != CodeUnreachable || e.Error.Message == "" || e.Error.Hint == "" {
		t.Errorf("envelope = %s", raw)
	}
	u, _ := url.Parse(addr)
	for _, leak := range []string{u.Host, "refused", "dial", "127.0.0.1"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("body leaks %q: %s", leak, raw)
		}
	}
}

func TestRedirectsStayInsideTheEnvironment(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/admin/users":
			http.Redirect(w, r, "/api/admin/users/", http.StatusTemporaryRedirect)
		case "/api/admin/dashboard/abs":
			w.Header().Set("Location", "http://"+r.Host+"/api/admin/dashboard/elsewhere?a=1")
			w.WriteHeader(http.StatusFound)
		default:
			w.Header().Set("Location", "https://evil.example/phish")
			w.WriteHeader(http.StatusFound)
		}
	}, nil)
	if loc := h.do(t, http.MethodGet, "/env/staging/api/admin/users", nil, nil).Header.Get("Location"); loc != "/env/staging/api/admin/users/" {
		t.Errorf("relative redirect = %q", loc)
	}
	if loc := h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/abs", nil, nil).Header.Get("Location"); loc != "/env/staging/api/admin/dashboard/elsewhere?a=1" {
		t.Errorf("absolute own-host redirect = %q", loc)
	}
	if loc := h.do(t, http.MethodGet, "/env/staging/api/admin/dashboard/foreign", nil, nil).Header.Get("Location"); loc != "" {
		t.Errorf("foreign redirect kept: %q", loc)
	}
}

func TestOneEnvironmentsTokenNeverReachesAnother(t *testing.T) {
	var aSaw, bSaw string
	a := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { aSaw = r.Header.Get("Authorization") }))
	b := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { bSaw = r.Header.Get("Authorization") }))
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	relay := New(testRegistry(testEnv(t, "alpha", a.URL), testEnv(t, "beta", b.URL)), relayRoutes())
	mux := http.NewServeMux()
	mux.Handle(router.RelayAdminAPIPattern, relay.Handler())
	srv := httptest.NewServer(obslog.RequestIDMiddleware(mux))
	t.Cleanup(srv.Close)

	for env, tok := range map[string]string{"alpha": "alpha-token", "beta": "beta-token"} {
		req, _ := http.NewRequest("GET", srv.URL+"/env/"+env+"/api/admin/dashboard/x", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if aSaw != "Bearer alpha-token" || bSaw != "Bearer beta-token" {
		t.Errorf("alpha saw %q, beta saw %q", aSaw, bSaw)
	}
}

func TestProberCachesAndTracksOutage(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	var probes atomic.Int64
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		if r.URL.Path != "/api/admin/env" || r.Header.Get("Authorization") != "" {
			t.Errorf("probe %s with auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if !up.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(remote.Close)

	reg := testRegistry(testEnv(t, "staging", remote.URL))
	p := NewProber(reg, New(reg, relayRoutes()))
	now := time.Date(2026, 11, 7, 9, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }

	rows := p.Snapshot(t.Context())
	if len(rows) != 2 || !rows[0].Local || rows[0].Name != "production" || !rows[1].Reachable || rows[1].UnreachableSince != "" {
		t.Fatalf("rows = %+v", rows)
	}
	up.Store(false)
	now = now.Add(5 * time.Second)
	p.Snapshot(t.Context())
	if probes.Load() != 1 {
		t.Errorf("probes = %d inside the TTL, want 1", probes.Load())
	}
	now = now.Add(ProbeTTL)
	rows = p.Snapshot(t.Context())
	if rows[1].Reachable || rows[1].UnreachableSince != now.UTC().Format(time.RFC3339) {
		t.Fatalf("after outage: %+v", rows[1])
	}
	first := rows[1].UnreachableSince
	now = now.Add(ProbeTTL)
	if rows = p.Snapshot(t.Context()); rows[1].UnreachableSince != first {
		t.Errorf("outage start moved: %q then %q", first, rows[1].UnreachableSince)
	}
	up.Store(true)
	now = now.Add(ProbeTTL)
	if rows = p.Snapshot(t.Context()); !rows[1].Reachable || rows[1].UnreachableSince != "" {
		t.Errorf("recovered: %+v", rows[1])
	}
}

func TestSelfHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	SelfHandler(testRegistry()).ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/env", nil))
	var got Self
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got != (Self{Name: "production", Kind: "production", Label: "Live game"}) {
		t.Errorf("self = %+v", got)
	}
}
