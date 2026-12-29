package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/link"
	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// Probe is one regional service the agent reports on: its metrics listener's base
// URL, whose /readyz says whether it is healthy and whose /metrics carries its
// <name>_build_info version (and, for the allocator, its pool by state).
type Probe struct {
	Name string
	URL  string // e.g. http://allocator:9090
}

// Config is the agent's configuration.
type Config struct {
	// ControlURL is https://host:port of the control plane's link listener. "" takes the
	// address the enrolment token carries (and, once enrolled, the one saved with the state).
	ControlURL string
	// Token is the one-time enrolment token; needed only while the node is not enrolled.
	Token string
	// Node is this node's id, the certificate's CN.
	Node string
	// Region, when set, is the region this host is configured to serve (the allocator's
	// ALLOCATOR_REGION). A token or a saved enrolment for another region is refused, so a
	// token pasted on the wrong host cannot make it report under someone else's name.
	Region   string
	StateDir string
	Version  string
	Probes   []Probe
	// HeartbeatInterval is how often a heartbeat is sent (15 s by default).
	HeartbeatInterval time.Duration
	// JWKSFile, when set, is where the player key set is written for a regional gateway
	// (GATEWAY_PLAYER_JWKS_FILE). JWKSInterval is how often it is refreshed.
	JWKSFile     string
	JWKSInterval time.Duration
	// Timeout bounds one request to the control plane or a probe.
	Timeout time.Duration
	Now     func() time.Time
	Log     *slog.Logger
	// Dial, when set, replaces the network dialer (tests).
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// AllocatorURL is the region's Allocator's internal listener: set, the agent relays the
	// control plane's calls to it (RunRelay) and reports its proxies (design/43 §6).
	AllocatorURL string
	// AllocatorKey is the matchmaker key the proxy list is read with; empty reports none.
	AllocatorKey string
}

func (c *Config) defaults() {
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = 15 * time.Second
	}
	if c.JWKSInterval <= 0 {
		c.JWKSInterval = 5 * time.Minute
	}
	if c.Timeout <= 0 {
		c.Timeout = 10 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// ErrRefused is a definite refusal by the control plane: a spent, expired or unknown
// token, or a revoked certificate. Retrying the same request will not help.
var ErrRefused = errors.New("refused by the control plane")

// Enroll spends cfg.Token: it generates a key, sends a CSR for (the token's
// jurisdiction and region, cfg.Node) to the control plane, checks the server against
// the CA pin the token carries, and returns the saved state.
func Enroll(ctx context.Context, cfg Config) (*State, error) {
	cfg.defaults()
	tok, err := token.Parse(cfg.Token)
	if err != nil {
		return nil, err
	}
	controlURL := cfg.ControlURL
	if controlURL == "" {
		controlURL = tok.URL
	}
	if controlURL == "" {
		return nil, errors.New("no control plane address: the token carries none, so set FLEET_AGENT_CONTROL_URL")
	}
	host, err := hostOf(controlURL)
	if err != nil {
		return nil, err
	}
	if cfg.Region != "" && tok.Region != cfg.Region {
		return nil, fmt.Errorf("the enrolment token is for region %q, but this host is configured as region %q", tok.Region, cfg.Region)
	}
	id := pki.Identity{Jurisdiction: tok.Jurisdiction, Region: tok.Region, Node: cfg.Node}
	if err := id.Validate(); err != nil {
		return nil, err
	}
	key, err := pki.NewNodeKey()
	if err != nil {
		return nil, err
	}
	csr, err := pki.NewCSR(key, id)
	if err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		// The chain is checked by verifyPinned below, against the pinned CA, not
		// against the system roots: the control plane's CA is private.
		InsecureSkipVerify:    true, //nolint:gosec // replaced by verifyPinned
		VerifyPeerCertificate: verifyPinned(tok.Pin, host, cfg.Now),
	}
	client := httpClient(tlsCfg, cfg)
	var resp link.CertResponse
	if err := post(ctx, client, controlURL+"/"+link.Version+"/enroll", link.EnrollRequest{Token: tok.Encode(), CSR: string(csr)}, &resp); err != nil {
		return nil, fmt.Errorf("enrol: %w", err)
	}
	st, err := stateFrom(resp, key, controlURL)
	if err != nil {
		return nil, err
	}
	if st.Identity != id {
		return nil, fmt.Errorf("the control plane issued a certificate for %s, not %s", st.Identity, id)
	}
	if err := st.Save(cfg.StateDir); err != nil {
		return nil, fmt.Errorf("save the enrolment: %w", err)
	}
	return st, nil
}

// verifyPinned accepts the server's chain only if it contains a CA certificate whose
// pin is pin and the leaf verifies against that CA for host.
func verifyPinned(pin, host string, now func() time.Time) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return errors.New("the control plane presented no certificate")
		}
		certs := make([]*x509.Certificate, 0, len(raw))
		for _, r := range raw {
			c, err := x509.ParseCertificate(r)
			if err != nil {
				return err
			}
			certs = append(certs, c)
		}
		pool := x509.NewCertPool()
		found := false
		for _, c := range certs[1:] {
			if c.IsCA && pki.PinOf(c) == pin {
				pool.AddCert(c)
				found = true
			}
		}
		if !found {
			return errors.New("the control plane's CA does not match the pin in the enrolment token: is this the right control plane?")
		}
		_, err := certs[0].Verify(x509.VerifyOptions{
			DNSName: host, Roots: pool, CurrentTime: now(),
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		})
		if err != nil {
			return fmt.Errorf("the control plane's certificate does not verify (check this host's clock): %w", err)
		}
		return nil
	}
}

func stateFrom(resp link.CertResponse, key crypto.Signer, controlURL string) (*State, error) {
	certs, err := pki.ParseCertificates([]byte(resp.Certificate))
	if err != nil {
		return nil, fmt.Errorf("the issued certificate: %w", err)
	}
	ca, err := pki.ParseCertificates([]byte(resp.CABundle))
	if err != nil {
		return nil, fmt.Errorf("the CA bundle: %w", err)
	}
	id, err := pki.IdentityOf(certs[0])
	if err != nil {
		return nil, err
	}
	return &State{Identity: id, ControlURL: controlURL, Key: key, Cert: certs[0], CA: ca}, nil
}

// Agent runs the link for an enrolled node.
type Agent struct {
	cfg   Config
	state atomic.Pointer[State]
	// skew is the control plane's clock minus ours, from the last answer that carried
	// the server's time, in nanoseconds.
	skew atomic.Int64
	// lastOK is when the last heartbeat was accepted (Unix nanoseconds, agent clock); 0 before one.
	lastOK atomic.Int64

	mu       sync.Mutex
	client   *http.Client
	clientOf *x509.Certificate
	jwksSeen []byte
}

// New loads the node's state, enrolling first with cfg.Token when there is none.
func New(ctx context.Context, cfg Config) (*Agent, error) {
	cfg.defaults()
	st, err := LoadState(cfg.StateDir)
	if errors.Is(err, ErrNotEnrolled) {
		if strings.TrimSpace(cfg.Token) == "" {
			return nil, errors.New("this node is not enrolled and no enrolment token is set (FLEET_AGENT_TOKEN); mint one in the console under Fleet")
		}
		cfg.Log.Info("not enrolled yet: enrolling with the token", slog.String("node", cfg.Node))
		st, err = Enroll(ctx, cfg)
	}
	if err != nil {
		return nil, err
	}
	if cfg.Region != "" && st.Identity.Region != cfg.Region {
		return nil, fmt.Errorf("this node is enrolled in region %q, but is configured as region %q", st.Identity.Region, cfg.Region)
	}
	if cfg.ControlURL == "" {
		cfg.ControlURL = st.ControlURL
	}
	a := &Agent{cfg: cfg}
	a.state.Store(st)
	cfg.Log.Info("enrolled", slog.String("identity", st.Identity.String()), slog.Time("cert_not_after", st.Cert.NotAfter))
	return a, nil
}

// StateDir is where the node's state is kept.
func (a *Agent) StateDir() string { return a.cfg.StateDir }

// State is the node's current state.
func (a *Agent) State() *State { return a.state.Load() }

// Now is the agent's best estimate of the control plane's clock.
func (a *Agent) Now() time.Time { return a.cfg.Now().Add(time.Duration(a.skew.Load())) }

func (a *Agent) observe(server time.Time) {
	if !server.IsZero() {
		a.skew.Store(int64(server.Sub(a.cfg.Now())))
	}
}

// mtls is the client for the current certificate, rebuilt when it changes.
func (a *Agent) mtls() (*http.Client, error) {
	st := a.State()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.client != nil && a.clientOf == st.Cert {
		return a.client, nil
	}
	host, err := hostOf(a.cfg.ControlURL)
	if err != nil {
		return nil, err
	}
	leaf := tls.Certificate{Certificate: [][]byte{st.Cert.Raw}, PrivateKey: st.Key, Leaf: st.Cert}
	if a.client != nil {
		a.client.CloseIdleConnections()
	}
	a.client = httpClient(&tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    st.Pool(),
		ServerName: host,
		Time:       a.cfg.Now,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &leaf, nil
		},
	}, a.cfg)
	a.clientOf = st.Cert
	return a.client, nil
}

// Heartbeat probes the regional services and reports them.
func (a *Agent) Heartbeat(ctx context.Context) error {
	client, err := a.mtls()
	if err != nil {
		return err
	}
	hb := a.collect(ctx)
	var resp link.HeartbeatResponse
	if err := post(ctx, client, a.cfg.ControlURL+"/"+link.Version+"/heartbeat", hb, &resp); err != nil {
		return err
	}
	a.observe(resp.ServerTime)
	a.lastOK.Store(a.cfg.Now().UnixNano())
	if resp.CABundle != "" {
		if ca, err := pki.ParseCertificates([]byte(resp.CABundle)); err == nil && !sameCerts(ca, a.State().CA) {
			st := *a.State()
			st.CA = ca
			if err := st.Save(a.cfg.StateDir); err != nil {
				return fmt.Errorf("save the new CA bundle: %w", err)
			}
			a.state.Store(&st)
			a.cfg.Log.Info("the control plane's CA bundle changed; saved it", slog.Int("certificates", len(ca)))
		}
	}
	return nil
}

// LastHeartbeat is when the control plane last accepted a heartbeat; zero before one.
func (a *Agent) LastHeartbeat() time.Time {
	n := a.lastOK.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// RenewDue reports whether the certificate is two thirds through its life, by the
// control plane's clock as best known.
func (a *Agent) RenewDue() bool { return !a.Now().Before(pki.RenewAt(a.State().Cert)) }

// Renew replaces the node's certificate with a fresh one over a fresh key.
func (a *Agent) Renew(ctx context.Context) error {
	client, err := a.mtls()
	if err != nil {
		return err
	}
	st := a.State()
	key, err := pki.NewNodeKey()
	if err != nil {
		return err
	}
	csr, err := pki.NewCSR(key, st.Identity)
	if err != nil {
		return err
	}
	var resp link.CertResponse
	if err := post(ctx, client, a.cfg.ControlURL+"/"+link.Version+"/renew", link.RenewRequest{CSR: string(csr)}, &resp); err != nil {
		return fmt.Errorf("renew: %w", err)
	}
	a.observe(resp.ServerTime)
	next, err := stateFrom(resp, key, st.ControlURL)
	if err != nil {
		return err
	}
	if next.Identity != st.Identity {
		return fmt.Errorf("the control plane renewed %s as %s", st.Identity, next.Identity)
	}
	if err := next.Save(a.cfg.StateDir); err != nil {
		return fmt.Errorf("save the renewed certificate: %w", err)
	}
	a.state.Store(next)
	a.cfg.Log.Info("certificate renewed", slog.Time("not_after", next.Cert.NotAfter))
	return nil
}

// SyncJWKS fetches the player key set and writes it to cfg.JWKSFile when it changed.
// A regional gateway reads that file exactly as the core gateway reads the one Auth
// exports, so it verifies player tokens without asking the control plane per request.
func (a *Agent) SyncJWKS(ctx context.Context) error {
	if a.cfg.JWKSFile == "" {
		return nil
	}
	client, err := a.mtls()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.ControlURL+"/"+link.Version+"/player-jwks", nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return tlsRefusal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return refusal(res.StatusCode, raw)
	}
	if err := link.PublicOnly(raw); err != nil {
		return fmt.Errorf("the control plane sent an unusable key set: %w", err)
	}
	a.mu.Lock()
	same := bytes.Equal(raw, a.jwksSeen)
	a.mu.Unlock()
	if same {
		return nil
	}
	if err := writeAtomic(a.cfg.JWKSFile, raw, 0o644); err != nil {
		return err
	}
	a.mu.Lock()
	a.jwksSeen = raw
	a.mu.Unlock()
	a.cfg.Log.Info("player key set updated", slog.String("file", a.cfg.JWKSFile))
	return nil
}

// Run heartbeats, renews and syncs until ctx ends. A refusal (a revoked certificate,
// a removed region) is logged loudly and retried slowly: the operator may have removed
// the region on purpose, and a node must not hammer its control plane over it.
func (a *Agent) Run(ctx context.Context) error {
	beat := time.NewTicker(a.cfg.HeartbeatInterval)
	defer beat.Stop()
	var lastJWKS time.Time
	refusedUntil := time.Time{}
	for {
		if a.cfg.Now().After(refusedUntil) {
			if a.RenewDue() {
				if err := a.Renew(ctx); err != nil {
					a.cfg.Log.Error("certificate renewal failed; will retry", slog.Any("error", err), slog.Time("not_after", a.State().Cert.NotAfter))
				}
			}
			if err := a.Heartbeat(ctx); err != nil {
				level := slog.LevelWarn
				if errors.Is(err, ErrRefused) {
					level = slog.LevelError
					refusedUntil = a.cfg.Now().Add(5 * time.Minute)
				}
				a.cfg.Log.Log(ctx, level, "heartbeat failed", slog.Any("error", err))
			}
			if a.cfg.JWKSFile != "" && a.cfg.Now().Sub(lastJWKS) >= a.cfg.JWKSInterval {
				if err := a.SyncJWKS(ctx); err != nil {
					a.cfg.Log.Warn("player key set sync failed; the last one stays in force", slog.Any("error", err))
				} else {
					lastJWKS = a.cfg.Now()
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-beat.C:
		}
	}
}

var (
	buildInfo = regexp.MustCompile(`^[a-z_]+_build_info\{[^}]*version="([^"]*)"`)
	poolLine  = regexp.MustCompile(`^allocator_servers\{[^}]*state="([a-z_]+)"[^}]*\}\s+([0-9.eE+-]+)`)
)

// collect probes every configured service.
func (a *Agent) collect(ctx context.Context) link.Heartbeat {
	hb := link.Heartbeat{Version: a.cfg.Version, SentAt: a.cfg.Now(), Capacity: map[string]int64{}}
	healthy := 0
	client := &http.Client{Timeout: a.cfg.Timeout}
	for _, p := range a.cfg.Probes {
		sv := link.ServiceStatus{Name: p.Name}
		if err := probeReady(ctx, client, p.URL+"/readyz"); err != nil {
			sv.Detail = truncate(err.Error(), 200)
		} else {
			sv.Healthy = true
			healthy++
		}
		version, pool := probeMetrics(ctx, client, p.URL+"/metrics")
		sv.Version = version
		for state, n := range pool {
			hb.Capacity["servers_"+state] += n
		}
		hb.Services = append(hb.Services, sv)
	}
	hb.Proxies = a.proxies(ctx)
	switch {
	case healthy == len(a.cfg.Probes):
		hb.Health = "ok"
	case healthy == 0:
		hb.Health = "down"
	default:
		hb.Health = "degraded"
	}
	return hb
}

func probeReady(ctx context.Context, client *http.Client, u string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("not reachable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return fmt.Errorf("readyz %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// probeMetrics reads a service's version from its *_build_info metric and, when it has
// one, the allocator's pool by state.
func probeMetrics(ctx context.Context, client *http.Client, u string) (string, map[string]int64) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", nil
	}
	res, err := client.Do(req)
	if err != nil {
		return "", nil
	}
	defer res.Body.Close()
	version := ""
	pool := map[string]int64{}
	sc := bufio.NewScanner(io.LimitReader(res.Body, 4<<20))
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	for sc.Scan() {
		line := sc.Text()
		if m := buildInfo.FindStringSubmatch(line); m != nil && version == "" {
			version = truncate(m[1], 64)
		}
		if m := poolLine.FindStringSubmatch(line); m != nil {
			if f, err := strconv.ParseFloat(m[2], 64); err == nil && f >= 0 {
				pool[m[1]] += int64(f)
			}
		}
	}
	return version, pool
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func sameCerts(a, b []*x509.Certificate) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].Equal(b[i]) {
			return false
		}
	}
	return true
}

func hostOf(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", fmt.Errorf("the control plane address %q is not https://host:port", raw)
	}
	return u.Hostname(), nil
}

func httpClient(tlsCfg *tls.Config, cfg Config) *http.Client {
	tr := &http.Transport{
		TLSClientConfig:     tlsCfg,
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     5 * time.Minute,
		TLSHandshakeTimeout: cfg.Timeout,
	}
	if cfg.Dial != nil {
		tr.DialContext = cfg.Dial
	}
	return &http.Client{Transport: tr, Timeout: cfg.Timeout}
}

func post(ctx context.Context, client *http.Client, u string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return tlsRefusal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return refusal(res.StatusCode, data)
	}
	return json.Unmarshal(data, out)
}

// tlsRefusal turns a TLS alert from the control plane (it refused the certificate at
// the handshake: revoked, of a removed region, from another CA) into ErrRefused.
func tlsRefusal(err error) error {
	if strings.Contains(err.Error(), "remote error: tls:") {
		return fmt.Errorf("%w: %v", ErrRefused, err)
	}
	return err
}

func refusal(status int, body []byte) error {
	var e link.ErrorBody
	_ = json.Unmarshal(body, &e)
	msg := fmt.Sprintf("%d %s: %s", status, e.Error.Code, e.Error.Message)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Errorf("%w: %s", ErrRefused, msg)
	}
	return errors.New(msg)
}

// ParseProbes reads FLEET_AGENT_PROBES: name=url pairs separated by commas.
func ParseProbes(s string) ([]Probe, error) {
	var out []Probe
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, u, ok := strings.Cut(part, "=")
		if !ok || !pki.ValidID(name) {
			return nil, fmt.Errorf("probe %q is not name=http://host:port", part)
		}
		pu, err := url.Parse(u)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
			return nil, fmt.Errorf("probe %q: %q is not http://host:port", name, u)
		}
		out = append(out, Probe{Name: name, URL: strings.TrimRight(u, "/")})
	}
	return out, nil
}

// readFileTrim reads a secret file's single line.
func readFileTrim(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// TokenFromFile reads an enrolment token from a file; a missing file is "".
func TokenFromFile(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	s, err := readFileTrim(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return s, err
}
