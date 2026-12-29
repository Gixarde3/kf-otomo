package federation

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/apierr"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/authn"
)

// The headers the console tells a member who is asking. They are believed only on a connection
// authenticated by the console's client certificate; the member strips any copy of them before its
// own route table sees the request.
const (
	HeaderConsole = "X-Otomo-Federation-Console"
	HeaderSubject = "X-Otomo-Federation-Subject"
	HeaderName    = "X-Otomo-Federation-Name"
	HeaderRole    = "X-Otomo-Federation-Role"
)

// Relay limits.
const (
	maxRequestBody  = 64 << 10
	maxResponseBody = 16 << 20
	relayTimeout    = 30 * time.Second
	reloadEvery     = 5 * time.Second
)

// Refusal codes the console relay answers with; the admin UI keys its messages off them.
const (
	CodeUnknownMember      = "unknown_member"
	CodeNoJurisdictionRole = "no_jurisdiction_role"
	CodeInsufficientRole   = "insufficient_role"
	CodeMemberUnreachable  = "member_unreachable"
	CodeMemberTooLarge     = "member_response_too_large"
)

// Console is the console side: the members this console may reach and the client certificate it
// reaches them with, re-read from GATEWAY_DEV_FEDERATION_CONSOLE_DIR as the fleet service rewrites it.
type Console struct {
	dir      string
	boundary *Boundary
	cert     *keyPair
	log      *slog.Logger

	mu      sync.Mutex
	state   *consoleState
	checked time.Time
}

type consoleState struct {
	doc     MembersDoc
	members map[string]MemberEntry
	pool    *x509.CertPool
	mod     time.Time // members.json
	modCA   time.Time
	clients map[string]*http.Client
}

// LoadConsole reads the console directory. A directory that does not load stops the gateway at
// start, so a misconfigured federation shows as a failed start, not as a half-working relay.
func LoadConsole(dir string, log *slog.Logger) (*Console, error) {
	if log == nil {
		log = slog.Default()
	}
	cert, err := newKeyPair(dir, ClientCertFile, ClientKeyFile)
	if err != nil {
		return nil, fmt.Errorf("the console's client certificate: %w", err)
	}
	c := &Console{dir: dir, boundary: NewBoundary(), cert: cert, log: log}
	st, err := c.load(nil)
	if err != nil {
		return nil, err
	}
	c.state = st
	c.checked = time.Now()
	return c, nil
}

func (c *Console) load(prev *consoleState) (*consoleState, error) {
	mp, cp := filepath.Join(c.dir, MembersFile), filepath.Join(c.dir, CABundleFile)
	sm, err := os.Stat(mp)
	if err != nil {
		return nil, err
	}
	sc, err := os.Stat(cp)
	if err != nil {
		return nil, err
	}
	if prev != nil && sm.ModTime().Equal(prev.mod) && sc.ModTime().Equal(prev.modCA) {
		return prev, nil
	}
	var doc MembersDoc
	if err := readJSON(mp, &doc); err != nil {
		return nil, err
	}
	if doc.Console == "" {
		return nil, fmt.Errorf("%s names no console", mp)
	}
	pool, err := readPool(cp)
	if err != nil {
		return nil, err
	}
	st := &consoleState{doc: doc, members: map[string]MemberEntry{}, pool: pool, mod: sm.ModTime(), modCA: sc.ModTime(), clients: map[string]*http.Client{}}
	for _, m := range doc.Members {
		st.members[m.ID] = m
	}
	if prev != nil {
		for _, cl := range prev.clients {
			cl.CloseIdleConnections()
		}
		c.log.Info("federation: members reloaded", "members", len(doc.Members))
	}
	return st, nil
}

func (c *Console) current() *consoleState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.checked) < reloadEvery {
		return c.state
	}
	c.checked = time.Now()
	st, err := c.load(c.state)
	if err != nil {
		c.log.Warn("federation: the console directory does not load; keeping the last good copy", "err", err)
		return c.state
	}
	c.state = st
	return st
}

// client is the mutual-TLS client for one member: the console's certificate out, and in, a
// certificate from this console's CA naming the member (its only DNS SAN) whose serial is one the
// fleet service lists for it. A removed or re-enrolled member's old certificate is refused here.
func (c *Console) client(st *consoleState, m MemberEntry) *http.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cl, ok := st.clients[m.ID]; ok {
		return cl
	}
	serials := map[string]bool{}
	for _, s := range m.Serials {
		serials[s] = true
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    st.pool,
		ServerName: m.ID,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return c.cert.get()
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the member presented no certificate")
			}
			if !serials[hex.EncodeToString(cs.PeerCertificates[0].SerialNumber.Bytes())] {
				return fmt.Errorf("member %s presented a certificate this console does not list (revoked, or from an older enrolment)", m.ID)
			}
			return nil
		},
	}
	cl := &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			TLSClientConfig:     tlsCfg,
			ForceAttemptHTTP2:   true,
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			TLSHandshakeTimeout: 5 * time.Second,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     90 * time.Second,
		},
		Timeout:       relayTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	st.clients[m.ID] = cl
	return cl
}

// relayedRequestHeaders are the only request headers carried to a member.
var relayedRequestHeaders = []string{"Accept", "Accept-Language", "Content-Type", "If-Match", "If-None-Match"}

// relayedResponseHeaders are the only response headers carried back.
var relayedResponseHeaders = []string{"Content-Type", "Cache-Control", "Etag", "Last-Modified", "Retry-After"}

// Handler serves RelayPattern. The staff token has been verified by the route's auth middleware; the
// path value "member" names the member.
func (c *Console) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := authn.ClaimsFrom(r.Context())
		if claims == nil {
			apierr.WriteError(w, r, http.StatusUnauthorized, "missing_token", "an access token is required")
			return
		}
		name := r.PathValue("member")
		st := c.current()
		m, ok := st.members[name]
		if !ok {
			apierr.WriteError(w, r, http.StatusNotFound, CodeUnknownMember, "no control plane is federated under that name")
			return
		}
		role := ParseRole(claims.JR[name])
		if role == 0 {
			apierr.WriteError(w, r, http.StatusForbidden, CodeNoJurisdictionRole,
				"your account has no role in that jurisdiction; an admin grants one under Users")
			return
		}
		stripped := strings.TrimPrefix(r.URL.EscapedPath(), "/fed/"+name)
		rule, code := c.boundary.Classify(r.Method, stripped)
		if code != "" {
			c.log.Info("federation: refused at the data boundary", "member", name, "method", r.Method, "path", stripped, "code", code)
			apierr.WriteError(w, r, http.StatusForbidden, code,
				"that route is not operational data, so it does not leave its jurisdiction")
			return
		}
		if role < rule.MinRole {
			apierr.WriteError(w, r, http.StatusForbidden, CodeInsufficientRole, "your role in that jurisdiction is below this route's")
			return
		}

		var body io.Reader
		if r.Body != nil && r.Body != http.NoBody {
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
			if err != nil {
				apierr.WriteError(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "the request body is larger than the relay accepts")
				return
			}
			body = bytes.NewReader(raw)
		}
		target := m.URL + stripped
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		ctx, cancel := context.WithTimeout(r.Context(), relayTimeout)
		defer cancel()
		out, err := http.NewRequestWithContext(ctx, r.Method, target, body)
		if err != nil {
			apierr.WriteError(w, r, http.StatusBadRequest, CodeBadPath, "the path cannot be relayed")
			return
		}
		for _, h := range relayedRequestHeaders {
			if v := r.Header.Values(h); len(v) > 0 {
				out.Header[h] = v
			}
		}
		out.Header.Set("X-Request-Id", apierr.RequestIDFrom(r.Context()))
		out.Header.Set(HeaderConsole, st.doc.Console)
		out.Header.Set(HeaderSubject, claims.Subject)
		out.Header.Set(HeaderName, url.QueryEscape(truncate(claims.Name, 80)))
		out.Header.Set(HeaderRole, role.String())

		res, err := c.client(st, m).Do(out)
		if err != nil {
			c.log.Warn("federation: member unreachable", "member", name, "request_id", apierr.RequestIDFrom(r.Context()), "err", err)
			apierr.WriteErrorDetails(w, r, http.StatusBadGateway, CodeMemberUnreachable,
				"that control plane cannot be reached right now", map[string]string{"member": name})
			return
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBody+1))
		if err != nil || len(raw) > maxResponseBody {
			apierr.WriteErrorDetails(w, r, http.StatusBadGateway, CodeMemberTooLarge,
				"the answer from that control plane was too large or cut short", map[string]string{"member": name})
			return
		}
		for _, h := range relayedResponseHeaders {
			if v := res.Header.Values(h); len(v) > 0 {
				w.Header()[h] = v
			}
		}
		w.Header().Set("X-Otomo-Federation-Member", name)
		w.Header().Set("X-Otomo-Data-Class", string(rule.Class))
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(raw)
	})
}

type memberView struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Role is the caller's role in that jurisdiction; "" when it has none, and then the console shows
	// the member but cannot open it.
	Role string `json:"role"`
}

type federationView struct {
	Console string       `json:"console"`
	Members []memberView `json:"members"`
	Classes []Class      `json:"classes"`
}

// ListHandler serves GET /api/admin/federation: the members this console can reach, with the caller's
// role in each, and the data classes that cross.
func (c *Console) ListHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := authn.ClaimsFrom(r.Context())
		st := c.current()
		out := federationView{Console: st.doc.Console, Members: []memberView{}, Classes: classes()}
		for _, m := range st.doc.Members {
			mv := memberView{ID: m.ID, Label: m.Label}
			if claims != nil && ParseRole(claims.JR[m.ID]) != 0 {
				mv.Role = claims.JR[m.ID]
			}
			out.Members = append(out.Members, mv)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(out)
	})
}

// NotConfigured answers the federation routes on a gateway with no console directory.
func NotConfigured() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apierr.WriteError(w, r, http.StatusNotFound, "not_available", "this console federates no other control plane")
	})
}

func classes() []Class {
	seen := map[Class]bool{}
	var out []Class
	for _, r := range Rules() {
		if !seen[r.Class] {
			seen[r.Class] = true
			out = append(out, r.Class)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// truncate cuts s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
