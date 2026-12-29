package agent_test

import (
	"context"
	"crypto"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/agent"
	"github.com/otomo-live/otomo/services/fleet/internal/link"
	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// These tests run the real enrolment protocol end to end: a link listener on a loopback
// TLS port backed by the in-memory store, and the agent dialling it. Both ends read one
// fake clock, the agent's offset from it by a chosen skew.

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type env struct {
	t     *testing.T
	clock *clock
	ca    *pki.CA
	store *store.Mem
	link  *link.Server
	url   string
	jwks  string
}

const jurisdiction = "core"

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newEnv(t *testing.T) *env {
	t.Helper()
	c := &clock{now: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)}
	ca, err := pki.NewEphemeralCA("test CA", c.Now())
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMem()
	jwks := filepath.Join(t.TempDir(), "player_jwks.json")
	srv, err := link.New(link.Config{
		Jurisdiction: jurisdiction, Hosts: []string{"127.0.0.1"}, CertLifetime: pki.DefaultClientLifetime,
		PlayerJWKSFile: jwks, Now: c.Now, Log: quiet(),
	}, ca, st)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv.Handler(), TLSConfig: srv.TLSConfig(), ErrorLog: slog.NewLogLogger(quiet().Handler(), slog.LevelError)}
	go func() { _ = hs.Serve(tls.NewListener(ln, hs.TLSConfig)) }()
	t.Cleanup(func() { _ = hs.Close() })
	if err := st.CreateRegion(context.Background(), store.Region{ID: "west-1", CreatedAt: c.Now()}); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, clock: c, ca: ca, store: st, link: srv, url: "https://" + ln.Addr().String(), jwks: jwks}
}

// mint stores a token for region valid for ttl and returns its string.
func (e *env) mint(region string, ttl time.Duration) string {
	e.t.Helper()
	tok, err := token.New(jurisdiction, region, e.ca.Pin(), e.url)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.CreateToken(context.Background(), store.Token{
		ID: tok.ID, Region: region, SecretHash: token.SecretHash(tok.Secret), CreatedAt: e.clock.Now(), ExpiresAt: e.clock.Now().Add(ttl),
	}); err != nil {
		e.t.Fatal(err)
	}
	return tok.Encode()
}

func (e *env) config(tok, node string, skew time.Duration) agent.Config {
	return agent.Config{
		Token: tok, Node: node, StateDir: e.t.TempDir(), Version: "v1.4.0",
		Now: func() time.Time { return e.clock.Now().Add(skew) }, Log: quiet(), Timeout: 5 * time.Second,
	}
}

func (e *env) node(region, node string) store.Node {
	e.t.Helper()
	nodes, _ := e.store.ListNodes(context.Background())
	for _, n := range nodes {
		if n.Region == region && n.Node == node {
			return n
		}
	}
	e.t.Fatalf("no heartbeat recorded for %s/%s", region, node)
	return store.Node{}
}

func TestEnrolHeartbeatAndReload(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cfg := e.config(e.mint("west-1", 24*time.Hour), "node-1", 0)

	a, err := agent.New(ctx, cfg)
	if err != nil {
		t.Fatalf("enrol: %v", err)
	}
	want := pki.Identity{Jurisdiction: jurisdiction, Region: "west-1", Node: "node-1"}
	if a.State().Identity != want {
		t.Fatalf("identity %v", a.State().Identity)
	}
	if err := a.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	n := e.node("west-1", "node-1")
	if n.Version != "v1.4.0" || n.Health != "ok" || !n.CertNotAfter.Equal(a.State().Cert.NotAfter) {
		t.Fatalf("node %+v", n)
	}

	// A restart reads the saved state and does not need (or spend) a token.
	cfg.Token = ""
	b, err := agent.New(ctx, cfg)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if !b.State().Cert.Equal(a.State().Cert) {
		t.Fatal("restart did not reuse the saved certificate")
	}
	if err := b.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat after restart: %v", err)
	}
	if info, err := os.Stat(filepath.Join(cfg.StateDir, "node.key")); err != nil || info.Size() == 0 {
		t.Fatalf("node key not saved: %v", err)
	}
}

func TestNotEnrolledWithoutATokenSaysSo(t *testing.T) {
	e := newEnv(t)
	_, err := agent.New(context.Background(), e.config("", "node-1", 0))
	if err == nil || !strings.Contains(err.Error(), "not enrolled") {
		t.Fatalf("err = %v", err)
	}
}

func TestTokenIsSingleUse(t *testing.T) {
	e := newEnv(t)
	tok := e.mint("west-1", time.Hour)
	if _, err := agent.Enroll(context.Background(), e.config(tok, "node-1", 0)); err != nil {
		t.Fatal(err)
	}
	_, err := agent.Enroll(context.Background(), e.config(tok, "node-2", 0))
	if !errors.Is(err, agent.ErrRefused) {
		t.Fatalf("second use: %v, want ErrRefused", err)
	}
}

func TestTokenExpires(t *testing.T) {
	e := newEnv(t)
	tok := e.mint("west-1", time.Hour)
	e.clock.Advance(time.Hour)
	_, err := agent.Enroll(context.Background(), e.config(tok, "node-1", 0))
	if !errors.Is(err, agent.ErrRefused) {
		t.Fatalf("after expiry: %v, want ErrRefused", err)
	}
}

func TestBadCSRDoesNotSpendTheToken(t *testing.T) {
	e := newEnv(t)
	tok := e.mint("west-1", time.Hour)
	// A CSR for another region, sent by hand.
	key, _ := pki.NewNodeKey()
	csr, _ := pki.NewCSR(key, pki.Identity{Jurisdiction: jurisdiction, Region: "east-1", Node: "node-1"})
	status, code := rawEnroll(t, e, tok, string(csr))
	if status != http.StatusBadRequest || code != "invalid_csr" {
		t.Fatalf("bad CSR: %d %s", status, code)
	}
	if _, err := agent.Enroll(context.Background(), e.config(tok, "node-1", 0)); err != nil {
		t.Fatalf("the token was spent by a refused CSR: %v", err)
	}
}

func TestEditedTokenRegionIsRefusedAndNotSpent(t *testing.T) {
	e := newEnv(t)
	if err := e.store.CreateRegion(context.Background(), store.Region{ID: "east-1", CreatedAt: e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	raw := e.mint("west-1", time.Hour)
	tok, _ := token.Parse(raw)
	edited := tok
	edited.Region = "east-1"
	if _, err := agent.Enroll(context.Background(), e.config(edited.Encode(), "node-1", 0)); !errors.Is(err, agent.ErrRefused) {
		t.Fatalf("edited token: %v, want ErrRefused", err)
	}
	if _, err := agent.Enroll(context.Background(), e.config(raw, "node-1", 0)); err != nil {
		t.Fatalf("the original token was spent by the edited one: %v", err)
	}
}

func TestForeignTokensAreRefused(t *testing.T) {
	e := newEnv(t)
	raw := e.mint("west-1", time.Hour)
	tok, _ := token.Parse(raw)
	other := tok
	other.Jurisdiction = "elsewhere"
	if status, code := rawEnroll(t, e, other.Encode(), ""); status != http.StatusUnauthorized || code != "invalid_token" {
		t.Fatalf("other jurisdiction: %d %s", status, code)
	}
}

func TestWrongCAIsRefusedByTheRegion(t *testing.T) {
	e := newEnv(t)
	raw := e.mint("west-1", time.Hour)
	tok, _ := token.Parse(raw)
	// The token pins a CA the server does not have: someone else's control plane, or an
	// interception. The agent must refuse before it sends the token.
	impostor, _ := pki.NewEphemeralCA("impostor", e.clock.Now())
	tok.Pin = impostor.Pin()
	_, err := agent.Enroll(context.Background(), e.config(tok.Encode(), "node-1", 0))
	if err == nil || !strings.Contains(err.Error(), "pin") {
		t.Fatalf("err = %v, want a pin mismatch", err)
	}
	// The real token was never sent, so it still works.
	if _, err := agent.Enroll(context.Background(), e.config(raw, "node-1", 0)); err != nil {
		t.Fatalf("real token: %v", err)
	}
}

func TestCertificateFromAnotherCAIsRefusedByTheControlPlane(t *testing.T) {
	e := newEnv(t)
	other, _ := pki.NewEphemeralCA("other", e.clock.Now())
	id := pki.Identity{Jurisdiction: jurisdiction, Region: "west-1", Node: "node-1"}
	key, _ := pki.NewNodeKey()
	csrPEM, _ := pki.NewCSR(key, id)
	csr, _ := pki.ValidateCSR(csrPEM, id)
	cert, _ := other.IssueClient(csr, id, time.Hour, e.clock.Now())
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: e.ca.Pool(), Time: e.clock.Now,
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}},
	}}}
	res, err := client.Post(e.url+"/v1/heartbeat", "application/json", strings.NewReader(`{"health":"ok"}`))
	if err == nil {
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			t.Fatal("a certificate from another CA was accepted")
		}
	}
}

func TestRotationAtTwoThirdsOfLife(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cfg := e.config(e.mint("west-1", time.Hour), "node-1", 0)
	a, err := agent.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	first := a.State().Cert
	if a.RenewDue() {
		t.Fatal("renewal due straight after enrolment")
	}
	e.clock.Advance(pki.RenewAt(first).Sub(e.clock.Now()) - time.Minute)
	if a.RenewDue() {
		t.Fatal("renewal due before two thirds of the certificate's life")
	}
	e.clock.Advance(2 * time.Minute)
	if !a.RenewDue() {
		t.Fatal("renewal not due after two thirds of the certificate's life")
	}
	if err := a.Renew(ctx); err != nil {
		t.Fatalf("renew: %v", err)
	}
	second := a.State().Cert
	if second.Equal(first) || pki.SerialHex(second) == pki.SerialHex(first) {
		t.Fatal("renewal did not replace the certificate")
	}
	if a.State().Key.Public().(interface{ Equal(crypto.PublicKey) bool }).Equal(first.PublicKey) {
		t.Fatal("renewal reused the old key")
	}
	if !second.NotAfter.After(first.NotAfter) {
		t.Fatal("the renewed certificate does not outlast the old one")
	}
	if err := a.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat on the renewed certificate: %v", err)
	}
	// The renewed state is what a restart loads.
	st, err := agent.LoadState(cfg.StateDir)
	if err != nil || !st.Cert.Equal(second) {
		t.Fatalf("a restart would not load the renewed certificate: %v", err)
	}
}

func TestAnExpiredCertificateCannotRenew(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, err := agent.New(ctx, e.config(e.mint("west-1", time.Hour), "node-1", 0))
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(pki.DefaultClientLifetime + time.Minute)
	if err := a.Renew(ctx); err == nil {
		t.Fatal("renewed with an expired certificate: a node offline past its certificate must re-enrol")
	}
}

func TestRemovingTheRegionRefusesItsCertificates(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, err := agent.New(ctx, e.config(e.mint("west-1", time.Hour), "node-1", 0))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	// The heartbeat above left a keep-alive connection open: removal must be enforced on
	// it too, not only at the next handshake.
	if err := e.store.RemoveRegion(ctx, "west-1", "ops", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := a.Heartbeat(ctx); !errors.Is(err, agent.ErrRefused) {
		t.Fatalf("heartbeat after removal: %v, want ErrRefused", err)
	}
	if err := a.Renew(ctx); err == nil {
		t.Fatal("renewed after removal")
	}
	// A new connection is refused at the handshake.
	b, err := agent.New(ctx, agent.Config{StateDir: a.StateDir(), Node: "node-1", Now: e.clock.Now, Log: quiet(), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Heartbeat(ctx); err == nil {
		t.Fatal("a fresh connection with a removed region's certificate was accepted")
	}
}

func TestRevokingANodeRefusesItAndANewTokenReadmitsIt(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, err := agent.New(ctx, e.config(e.mint("west-1", time.Hour), "node-1", 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.RevokeNode(ctx, "west-1", "node-1", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := a.Heartbeat(ctx); err == nil {
		t.Fatal("heartbeat after revocation was accepted")
	}
	b, err := agent.New(ctx, e.config(e.mint("west-1", time.Hour), "node-1", 0))
	if err != nil {
		t.Fatalf("re-enrol: %v", err)
	}
	if err := b.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat after re-enrolment: %v", err)
	}
}

func TestClockSkewWithinTheAllowanceWorksAndIsMeasured(t *testing.T) {
	for _, skew := range []time.Duration{-3 * time.Minute, 3 * time.Minute} {
		t.Run(skew.String(), func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			a, err := agent.New(ctx, e.config(e.mint("west-1", time.Hour), "node-1", skew))
			if err != nil {
				t.Fatalf("enrol with %v of skew: %v", skew, err)
			}
			if err := a.Heartbeat(ctx); err != nil {
				t.Fatalf("heartbeat: %v", err)
			}
			if got := e.node("west-1", "node-1").ClockSkew; got != skew {
				t.Fatalf("recorded skew %v, want %v", got, skew)
			}
			// The agent now schedules by the control plane's clock, not its own.
			if !a.Now().Equal(e.clock.Now()) {
				t.Fatalf("agent's corrected clock %v, control plane %v", a.Now(), e.clock.Now())
			}
		})
	}
}

func TestRenewalIsScheduledByTheControlPlanesClock(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// The region's clock runs 4 minutes slow. Uncorrected, it would renew 4 minutes late;
	// with the server time from the heartbeat, it renews on the control plane's schedule.
	a, err := agent.New(ctx, e.config(e.mint("west-1", time.Hour), "node-1", -4*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(pki.RenewAt(a.State().Cert).Sub(e.clock.Now()) + time.Second)
	if !a.RenewDue() {
		t.Fatal("renewal not due by the control plane's clock")
	}
}

func TestClockSkewBeyondTheAllowanceFailsWithAClockHint(t *testing.T) {
	e := newEnv(t)
	_, err := agent.Enroll(context.Background(), e.config(e.mint("west-1", time.Hour), "node-1", -10*time.Minute))
	if err == nil || !strings.Contains(err.Error(), "clock") {
		t.Fatalf("err = %v, want a hint to check the clock", err)
	}
}

func TestPlayerKeySetSync(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cfg := e.config(e.mint("west-1", time.Hour), "node-1", 0)
	cfg.JWKSFile = filepath.Join(t.TempDir(), "player_jwks.json")
	a, err := agent.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SyncJWKS(ctx); err == nil {
		t.Fatal("synced a key set the control plane has not exported yet")
	}
	public := `{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"k1","x":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo","alg":"EdDSA","use":"sig"}]}`
	if err := os.WriteFile(e.jwks, []byte(public), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.SyncJWKS(ctx); err != nil {
		t.Fatalf("sync: %v", err)
	}
	got, _ := os.ReadFile(cfg.JWKSFile)
	if string(got) != public {
		t.Fatalf("wrote %q", got)
	}
	// A key set with private material is never sent, and the region keeps the last good one.
	private := `{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"k1","x":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo","d":"secret"}]}`
	if err := os.WriteFile(e.jwks, []byte(private), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.SyncJWKS(ctx); err == nil {
		t.Fatal("synced a key set with a private member")
	}
	got, _ = os.ReadFile(cfg.JWKSFile)
	if string(got) != public {
		t.Fatal("a refused sync replaced the last good key set")
	}
}

func TestHeartbeatReportsProbedServices(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	allocator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			_, _ = io.WriteString(w, "ok\n")
		case "/metrics":
			_, _ = io.WriteString(w, "# HELP x\nallocator_build_info{version=\"v1.4.0\"} 1\nallocator_servers{state=\"ready\"} 3\nallocator_servers{state=\"busy\"} 2\n")
		}
	}))
	defer allocator.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "allocator not reachable\n")
	}))
	defer proxy.Close()
	cfg := e.config(e.mint("west-1", time.Hour), "node-1", 0)
	cfg.Probes = []agent.Probe{{Name: "allocator", URL: allocator.URL}, {Name: "gameplay-proxy", URL: proxy.URL}}
	a, err := agent.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	n := e.node("west-1", "node-1")
	if n.Health != "degraded" || n.Capacity["servers_ready"] != 3 || n.Capacity["servers_busy"] != 2 || len(n.Services) != 2 {
		t.Fatalf("node %+v", n)
	}
	if n.Services[0].Version != "v1.4.0" || !n.Services[0].Healthy || n.Services[1].Healthy || !strings.Contains(n.Services[1].Detail, "503") {
		t.Fatalf("services %+v", n.Services)
	}
}

func TestParseProbes(t *testing.T) {
	got, err := agent.ParseProbes(" allocator=http://allocator:9090/ , gameplay-proxy=http://gameplay-proxy:9090")
	if err != nil || len(got) != 2 || got[0].URL != "http://allocator:9090" {
		t.Fatalf("ParseProbes = %+v, %v", got, err)
	}
	for _, bad := range []string{"allocator", "Bad=http://x", "a=ftp://x", "a=http://"} {
		if _, err := agent.ParseProbes(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// rawEnroll posts an enrolment by hand, trusting the test CA, and returns the status
// and error code.
func rawEnroll(t *testing.T, e *env, tok, csr string) (int, string) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: e.ca.Pool(), Time: e.clock.Now}}}
	body, _ := json.Marshal(link.EnrollRequest{Token: tok, CSR: csr})
	res, err := client.Post(e.url+"/v1/enroll", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var eb link.ErrorBody
	_ = json.NewDecoder(res.Body).Decode(&eb)
	return res.StatusCode, eb.Error.Code
}

func TestATokenForAnotherRegionIsRefusedBeforeItIsSpent(t *testing.T) {
	e := newEnv(t)
	tok := e.mint("west-1", time.Hour)
	cfg := e.config(tok, "node-1", 0)
	cfg.Region = "east-1"
	if _, err := agent.New(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "east-1") {
		t.Fatalf("err = %v", err)
	}
	cfg.Region = "west-1"
	if _, err := agent.New(context.Background(), cfg); err != nil {
		t.Fatalf("the right region after a refusal: %v", err)
	}
	cfg.Region = "east-1"
	cfg.Token = ""
	if _, err := agent.New(context.Background(), cfg); err == nil {
		t.Fatal("a saved enrolment for another region was accepted")
	}
}
