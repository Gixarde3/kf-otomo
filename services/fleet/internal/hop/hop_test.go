package hop

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type testCA struct {
	ca   *pki.CA
	pool *x509.CertPool
}

func newTestCA(t *testing.T, name string) testCA {
	t.Helper()
	ca, err := pki.NewEphemeralCA(name, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	return testCA{ca: ca, pool: pool}
}

func (c testCA) creds(t *testing.T, host string) *Credentials {
	t.Helper()
	key, cert, err := c.ca.IssueHop(host, []string{"127.0.0.1"}, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return &Credentials{Cert: tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}, Pool: c.pool}
}

// backend is the service behind the core hop; it records what it was sent.
type backend struct {
	srv  *httptest.Server
	hits atomic.Int64
	last atomic.Value // *http.Request headers as a string
}

func newBackend(t *testing.T) *backend {
	b := &backend{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.hits.Add(1)
		b.last.Store(fmt.Sprintf("host=%s path=%s query=%s xff=%s route=%q", r.Host, r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Forwarded-For"), r.Header.Get(RouteHeader)))
		_, _ = io.WriteString(w, "hello from session")
	}))
	t.Cleanup(b.srv.Close)
	return b
}

// coreHop starts a serve listener on 127.0.0.1 for route session:8080, served to edge from allowFrom.
func coreHop(t *testing.T, ca testCA, b *backend, allowFrom string) (*Hop, string) {
	t.Helper()
	cfg := &Config{
		Host: "core", Listen: "127.0.0.1:7400",
		Peers: []Peer{{Name: "edge", Addr: "127.0.0.1:7400", AllowFrom: []string{allowFrom}}},
		Serve: []Serve{
			{Route: "session:8080", To: b.srv.URL, Peers: []string{"edge"}},
		},
	}
	h, err := New(cfg, ca.creds(t, "core"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := h.serveServer()
	go func() { _ = srv.Serve(h.ServeListener(ln)) }()
	t.Cleanup(func() { _ = srv.Close() })
	return h, ln.Addr().String()
}

// edgeHop forwards session and config on port 8080 to core at coreAddr, from the given networks.
func edgeHop(t *testing.T, creds *Credentials, coreAddr, from string) *httptest.Server {
	t.Helper()
	cfg := &Config{
		Host:    "edge",
		Peers:   []Peer{{Name: "core", Addr: coreAddr, AllowFrom: []string{"127.0.0.1/32"}}},
		Forward: []Forward{{Listen: ":8080", Names: []string{"session", "config"}, Peer: "core", From: []string{from}}},
	}
	h, err := New(cfg, creds, quiet)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h.ForwardHandler(":8080"))
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, base, host, path string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+path, nil)
	req.Host = host
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

func TestACallCrossesTheHopUnchanged(t *testing.T) {
	ca := newTestCA(t, "hop CA")
	b := newBackend(t)
	_, coreAddr := coreHop(t, ca, b, "127.0.0.1/32")
	edge := edgeHop(t, ca.creds(t, "edge"), coreAddr, "127.0.0.0/8")

	status, body := get(t, edge.URL, "session:8080", "/v1/player/profile?x=1")
	if status != http.StatusOK || body != "hello from session" {
		t.Fatalf("through the hop: %d %q", status, body)
	}
	got, _ := b.last.Load().(string)
	// The service sees its own name, the caller's forwarding header untouched, and no hop header.
	if want := `host=session:8080 path=/v1/player/profile query=x=1 xff=198.51.100.7 route=""`; got != want {
		t.Fatalf("the service saw %s, want %s", got, want)
	}
}

func TestTheServeListenerRefusesPlainHTTP(t *testing.T) {
	ca := newTestCA(t, "hop CA")
	b := newBackend(t)
	_, coreAddr := coreHop(t, ca, b, "127.0.0.1/32")

	req, _ := http.NewRequest(http.MethodGet, "http://"+coreAddr+"/", nil)
	req.Host = "session:8080"
	req.Header.Set(RouteHeader, "session:8080")
	res, err := http.DefaultClient.Do(req)
	if err == nil {
		res.Body.Close()
		if res.StatusCode < 400 {
			t.Fatalf("plain HTTP answered %d", res.StatusCode)
		}
	}
	if b.hits.Load() != 0 {
		t.Fatal("a plain-HTTP request reached the service")
	}
}

func tlsGet(t *testing.T, addr string, creds *Credentials, serverPool *x509.CertPool) error {
	t.Helper()
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: serverPool, ServerName: "core"}
	if creds != nil {
		cfg.Certificates = []tls.Certificate{creds.Cert}
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 5 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/", nil)
	req.Host = "session:8080"
	req.Header.Set(RouteHeader, "session:8080")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

func TestTheServeListenerRefusesEveryoneButAPeer(t *testing.T) {
	ca := newTestCA(t, "hop CA")
	other := newTestCA(t, "another CA")
	b := newBackend(t)
	_, coreAddr := coreHop(t, ca, b, "127.0.0.1/32")

	cases := map[string]*Credentials{
		"no client certificate":        nil,
		"a certificate of another CA":  other.creds(t, "edge"),
		"a hop certificate of no peer": ca.creds(t, "other"),
	}
	for name, creds := range cases {
		t.Run(name, func(t *testing.T) {
			if err := tlsGet(t, coreAddr, creds, ca.pool); err == nil {
				t.Fatal("served")
			}
		})
	}
	if b.hits.Load() != 0 {
		t.Fatalf("%d refused requests reached the service", b.hits.Load())
	}
	if err := tlsGet(t, coreAddr, ca.creds(t, "edge"), ca.pool); err != nil {
		t.Fatalf("the peer itself was refused: %v", err)
	}
}

func TestAPeerFromAnAddressNotOnItsListIsRefused(t *testing.T) {
	ca := newTestCA(t, "hop CA")
	b := newBackend(t)
	h, coreAddr := coreHop(t, ca, b, "10.20.0.2/32") // the peer's WireGuard address; the test dials from 127.0.0.1
	if err := tlsGet(t, coreAddr, ca.creds(t, "edge"), ca.pool); err == nil {
		t.Fatal("a peer was served from an address not on its allow-list")
	}
	if b.hits.Load() != 0 || h.Refused() == 0 {
		t.Fatalf("hits %d, refused %d", b.hits.Load(), h.Refused())
	}
}

func TestARouteNotServedToThePeerIsRefused(t *testing.T) {
	ca := newTestCA(t, "hop CA")
	b := newBackend(t)
	_, coreAddr := coreHop(t, ca, b, "127.0.0.1/32")
	edge := edgeHop(t, ca.creds(t, "edge"), coreAddr, "127.0.0.0/8")
	// config:8081 is forwarded by the edge but core does not serve it.
	status, _ := get(t, edge.URL, "config:8080", "/")
	if status != http.StatusForbidden || b.hits.Load() != 0 {
		t.Fatalf("an unserved route: %d, hits %d", status, b.hits.Load())
	}
}

func TestTheForwardListenerRefusesOtherSourcesAndNames(t *testing.T) {
	ca := newTestCA(t, "hop CA")
	b := newBackend(t)
	_, coreAddr := coreHop(t, ca, b, "127.0.0.1/32")

	edge := edgeHop(t, ca.creds(t, "edge"), coreAddr, "172.31.251.0/24")
	if status, _ := get(t, edge.URL, "session:8080", "/"); status != http.StatusForbidden {
		t.Fatalf("a caller outside the forward's networks: %d", status)
	}
	open := edgeHop(t, ca.creds(t, "edge"), coreAddr, "127.0.0.0/8")
	if status, _ := get(t, open.URL, "postgres:8080", "/"); status != http.StatusNotFound {
		t.Fatalf("a name the hop does not forward: %d", status)
	}
	if b.hits.Load() != 0 {
		t.Fatal("a refused call reached the service")
	}
}

func TestTheEdgeRefusesAServerThatIsNotItsPeer(t *testing.T) {
	ca := newTestCA(t, "hop CA")
	b := newBackend(t)
	// A hop that calls itself "core" in config but holds edge's certificate is not core.
	cfg := &Config{Host: "core", Listen: "127.0.0.1:7400",
		Peers: []Peer{{Name: "edge", Addr: "127.0.0.1:7400", AllowFrom: []string{"127.0.0.1/32"}}},
		Serve: []Serve{{Route: "session:8080", To: b.srv.URL, Peers: []string{"edge"}}}}
	impostor, err := New(cfg, ca.creds(t, "intruder"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	srv := impostor.serveServer()
	go func() { _ = srv.Serve(impostor.ServeListener(ln)) }()
	t.Cleanup(func() { _ = srv.Close() })

	edge := edgeHop(t, ca.creds(t, "edge"), ln.Addr().String(), "127.0.0.0/8")
	if status, _ := get(t, edge.URL, "session:8080", "/"); status != http.StatusBadGateway {
		t.Fatalf("the edge used a server that is not core: %d", status)
	}
	if b.hits.Load() != 0 {
		t.Fatal("the call went through")
	}
}

func TestParseConfigRefusesUnsafeShapes(t *testing.T) {
	base := `{"host":"core","listen":%q,"tls":{"cert_file":"c","key_file":"k","ca_file":"a"},
	  "peers":[{"name":"edge","addr":"10.20.0.2:7400","allow_from":%s}],
	  "serve":[{"route":"session:8080","peers":["edge"]}]}`
	if _, err := ParseConfig([]byte(fmt.Sprintf(base, "10.20.0.1:7400", `["10.20.0.2/32"]`))); err != nil {
		t.Fatalf("a good config: %v", err)
	}
	for name, raw := range map[string]string{
		"a wildcard listener":   fmt.Sprintf(base, "0.0.0.0:7400", `["10.20.0.2/32"]`),
		"every interface":       fmt.Sprintf(base, ":7400", `["10.20.0.2/32"]`),
		"no allow-list":         fmt.Sprintf(base, "10.20.0.1:7400", `[]`),
		"an allow-list typo":    fmt.Sprintf(base, "10.20.0.1:7400", `["10.20.0.2"]`),
		"an unknown key":        strings.Replace(fmt.Sprintf(base, "10.20.0.1:7400", `["10.20.0.2/32"]`), `"host"`, `"hots":"x","host"`, 1),
		"a route to no peer":    strings.Replace(fmt.Sprintf(base, "10.20.0.1:7400", `["10.20.0.2/32"]`), `"peers":["edge"]`, `"peers":["db"]`, 1),
		"a serve without peers": strings.Replace(fmt.Sprintf(base, "10.20.0.1:7400", `["10.20.0.2/32"]`), `,"peers":["edge"]}]}`, `}]}`, 1),
	} {
		if _, err := ParseConfig([]byte(raw)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
