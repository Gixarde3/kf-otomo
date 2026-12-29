package federation

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/apierr"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// MemberConfig is a member control plane's federation listener.
type MemberConfig struct {
	// Dir is GATEWAY_DEV_FEDERATION_MEMBER_DIR, written by `fleet federate`.
	Dir string
	// MaxRole is GATEWAY_DEV_FEDERATION_MAX_ROLE: the highest role a console's staff act with here,
	// whatever role the console says they hold. viewer by default; never admin.
	MaxRole router.Role
	// MintURL is admin-auth's POST /internal/federation/token on this stack.
	MintURL string
	// MintKey is the key that route takes (GATEWAY_DEV_FEDERATION_MINT_KEY_FILE).
	MintKey []byte
	// AllowFrom, when not empty, are the only source addresses the listener accepts a connection
	// from (GATEWAY_DEV_FEDERATION_ALLOW_FROM): the console's address, as CIDRs.
	AllowFrom []netip.Prefix
	Log       *slog.Logger
	// HTTPClient reaches admin-auth; tests replace it.
	HTTPClient *http.Client
}

// Member is the member side.
type Member struct {
	cfg      MemberConfig
	doc      ConsoleDoc
	pool     *x509.CertPool
	cert     *keyPair
	boundary *Boundary
	minter   *minter
	log      *slog.Logger
}

// LoadMember reads the member directory and checks the configuration.
func LoadMember(cfg MemberConfig) (*Member, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.MaxRole != router.RoleViewer && cfg.MaxRole != router.RoleLiveOps {
		return nil, errors.New("the federation role cap must be viewer or live_ops")
	}
	if cfg.MintURL == "" || len(cfg.MintKey) < 32 {
		return nil, errors.New("the federation listener needs admin-auth's mint URL and a mint key of at least 32 bytes")
	}
	var doc ConsoleDoc
	if err := readJSON(filepath.Join(cfg.Dir, ConsoleFile), &doc); err != nil {
		return nil, fmt.Errorf("enrol with a console first (fleet federate): %w", err)
	}
	if doc.Console == "" || !strings.HasPrefix(doc.ClientURI, "urn:otomo:federation:console:") {
		return nil, fmt.Errorf("%s does not name a console", filepath.Join(cfg.Dir, ConsoleFile))
	}
	pool, err := readPool(filepath.Join(cfg.Dir, ConsoleCAFile))
	if err != nil {
		return nil, err
	}
	cert, err := newKeyPair(cfg.Dir, ServerCertFile, ServerKeyFile)
	if err != nil {
		return nil, fmt.Errorf("the federation listener's certificate: %w", err)
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	}
	return &Member{
		cfg: cfg, doc: doc, pool: pool, cert: cert, boundary: NewBoundary(), log: cfg.Log,
		minter: &minter{url: cfg.MintURL, key: cfg.MintKey, client: client, cache: map[string]minted{}},
	}, nil
}

// Console is the console this member trusts.
func (m *Member) Console() ConsoleDoc { return m.doc }

// TLSConfig is the listener's: TLS 1.3, and a client certificate that chains to the console's CA,
// is for client authentication, and carries the console's URI SAN and nothing else. A region's
// certificate from the same CA (DNS SAN, no URI) and the member's own (server only) are refused.
func (m *Member) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		ClientAuth:     tls.RequireAndVerifyClientCert,
		ClientCAs:      m.pool,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return m.cert.get() },
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no client certificate")
			}
			return m.checkConsole(cs.PeerCertificates[0])
		},
	}
}

func (m *Member) checkConsole(c *x509.Certificate) error {
	if len(c.URIs) != 1 || len(c.DNSNames) != 0 || len(c.IPAddresses) != 0 || len(c.EmailAddresses) != 0 {
		return errors.New("not a console certificate")
	}
	if c.URIs[0].String() != m.doc.ClientURI {
		return fmt.Errorf("a console certificate for %s, not %s", c.URIs[0], m.doc.ClientURI)
	}
	for _, u := range c.ExtKeyUsage {
		if u == x509.ExtKeyUsageClientAuth {
			return nil
		}
	}
	return errors.New("the certificate is not for client authentication")
}

// Handler holds a request from the console to the boundary and the role cap, swaps the console's
// assertion of who is asking for a token this stack's admin-auth minted, and hands it to inner: this
// gateway's own route table, whose auth verifies that token like any other.
func (m *Member) Handler(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || m.checkConsole(r.TLS.PeerCertificates[0]) != nil {
			apierr.WriteError(w, r, http.StatusForbidden, "not_a_console", "this listener serves the console this control plane enrolled with, over mutual TLS")
			return
		}
		if len(m.cfg.AllowFrom) > 0 && !allowedAddr(m.cfg.AllowFrom, r.RemoteAddr) {
			apierr.WriteError(w, r, http.StatusForbidden, "not_a_console", "connections are accepted from the console's address only")
			return
		}
		if r.Header.Get(HeaderConsole) != m.doc.Console {
			apierr.WriteError(w, r, http.StatusForbidden, "not_a_console", "the request names another console")
			return
		}
		subject := r.Header.Get(HeaderSubject)
		name, _ := url.QueryUnescape(r.Header.Get(HeaderName))
		role := RoleCap(ParseRole(r.Header.Get(HeaderRole)), m.cfg.MaxRole)
		if subject == "" || role == 0 {
			apierr.WriteError(w, r, http.StatusForbidden, CodeNoJurisdictionRole, "the console named no staff member with a role here")
			return
		}
		rule, code := m.boundary.Classify(r.Method, r.URL.EscapedPath())
		if code != "" {
			m.log.Warn("federation: refused at the data boundary", "console", m.doc.Console, "subject", subject,
				"method", r.Method, "path", r.URL.EscapedPath(), "code", code)
			apierr.WriteError(w, r, http.StatusForbidden, code, "that route is not operational data, so it does not leave this jurisdiction")
			return
		}
		if role < rule.MinRole {
			apierr.WriteError(w, r, http.StatusForbidden, CodeInsufficientRole,
				"this control plane caps a console's staff at "+m.cfg.MaxRole.String()+" here")
			return
		}
		tok, err := m.minter.token(r.Context(), m.doc.Console, subject, name, role.String())
		if err != nil {
			m.log.Error("federation: cannot mint a token for the request", "err", err)
			apierr.WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "this control plane cannot authorise the request right now")
			return
		}
		// Nothing the console sent may speak for anyone here: its own identity headers, any
		// credential, any forwarding claim. What is left is the method, path, query, body and the
		// content headers.
		for k := range r.Header {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "x-otomo-") || strings.HasPrefix(lk, "x-forwarded-") || lk == "forwarded" ||
				lk == "x-real-ip" || lk == "authorization" || lk == "cookie" {
				r.Header.Del(k)
			}
		}
		r.Header.Set("Authorization", "Bearer "+tok)
		inner.ServeHTTP(w, r)
	})
}

// Serve runs the federation listener on addr until ctx ends.
func (m *Member) Serve(ctx context.Context, addr string, h http.Handler, readTimeout, writeTimeout time.Duration) error {
	srv := &http.Server{
		Addr: addr, Handler: h, TLSConfig: m.TLSConfig(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: readTimeout, WriteTimeout: writeTimeout, IdleTimeout: 120 * time.Second,
		ErrorLog: slog.NewLogLogger(m.log.Handler(), slog.LevelWarn),
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("federation listener: %w", err)
	}
	if len(m.cfg.AllowFrom) > 0 {
		ln = &allowListener{Listener: ln, allow: m.cfg.AllowFrom, log: m.log}
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	m.log.Info("federation listener starting", "addr", addr, "console", m.doc.Console, "role_cap", m.cfg.MaxRole.String())
	if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type allowListener struct {
	net.Listener
	allow []netip.Prefix
	log   *slog.Logger
}

func (l *allowListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if allowedAddr(l.allow, c.RemoteAddr().String()) {
			return c, nil
		}
		l.log.Warn("federation listener: connection from outside GATEWAY_DEV_FEDERATION_ALLOW_FROM closed", "remote", c.RemoteAddr().String())
		_ = c.Close()
	}
}

func allowedAddr(list []netip.Prefix, remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	for _, p := range list {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// minter asks this stack's admin-auth for federated tokens and keeps each until a minute before it
// expires, so a console's page of a dozen calls costs one mint.
type minter struct {
	url    string
	key    []byte
	client *http.Client

	mu    sync.Mutex
	cache map[string]minted
}

type minted struct {
	token string
	until time.Time
}

const maxMintCache = 1024

func (mt *minter) token(ctx context.Context, console, subject, name, role string) (string, error) {
	key := console + "\x00" + subject + "\x00" + name + "\x00" + role
	now := time.Now()
	mt.mu.Lock()
	if c, ok := mt.cache[key]; ok && now.Before(c.until) {
		mt.mu.Unlock()
		return c.token, nil
	}
	mt.mu.Unlock()

	body, _ := json.Marshal(map[string]string{"console": console, "subject": subject, "name": name, "role": role})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, mt.url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+string(mt.key))
	req.Header.Set("Content-Type", "application/json")
	res, err := mt.client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("admin-auth answered %d: %s", res.StatusCode, bytes.TrimSpace(raw))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.AccessToken == "" {
		return "", errors.New("admin-auth's answer carries no token")
	}
	until := now.Add(time.Duration(out.ExpiresIn)*time.Second - time.Minute)
	mt.mu.Lock()
	if len(mt.cache) >= maxMintCache {
		mt.cache = map[string]minted{}
	}
	mt.cache[key] = minted{token: out.AccessToken, until: until}
	mt.mu.Unlock()
	return out.AccessToken, nil
}
