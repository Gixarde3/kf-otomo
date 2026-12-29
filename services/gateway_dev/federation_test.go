package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/config"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/federation"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/proxy"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/server"
)

// Console federation end to end (design/48): a console gateway_dev and a member gateway_dev, each
// with its own staff key set, a CA standing in for the console's fleet CA, and a stand-in for the
// member's admin-auth mint. What these tests hold is the data boundary: a console's staff reach a
// member's operational routes with a role in its jurisdiction, and never its players.

// fedCA is a small CA with the certificate shapes the fleet service issues (services/fleet/internal/pki).
type fedCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newFedCA(t *testing.T) *fedCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test fleet CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &fedCA{cert: cert, key: key}
}

var serialCounter atomic.Int64

// issue signs a leaf: dns and uri are its SANs, eku its usage. It returns the PEM pair and the leaf.
func (ca *fedCA) issue(t *testing.T, cn string, dns []string, uri string, eku x509.ExtKeyUsage) (certPEM, keyPEM []byte, leaf *x509.Certificate) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1000 + serialCounter.Add(1)), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		DNSNames: dns, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{eku},
	}
	if uri != "" {
		u, _ := url.Parse(uri)
		tmpl.URIs = []*url.URL{u}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ = x509.ParseCertificate(der)
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}), leaf
}

func (ca *fedCA) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})
}

func writeFiles(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

const consoleURI = "urn:otomo:federation:console:home"

type fedRig struct {
	ca *fedCA

	consoleURL   string
	consoleStaff *policyJWKS
	consoleDir   string

	memberURL    string // the federation listener
	memberPublic string // the member's ordinary public listener
	memberStaff  *policyJWKS
	memberHits   atomic.Int64
	mu           sync.Mutex
	memberSeen   []*http.Request
	minted       atomic.Value // last minted token
}

// newFedRig starts a member gateway_dev (federation listener with role cap maxRole) and a console
// gateway_dev that federates it as "south".
func newFedRig(t *testing.T, maxRole string) *fedRig {
	t.Helper()
	r := &fedRig{ca: newFedCA(t)}

	// --- the member ---
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.memberHits.Add(1)
		r.mu.Lock()
		r.memberSeen = append(r.memberSeen, req.Clone(context.Background()))
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "leak=1")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(upstream.Close)
	r.memberStaff = newPolicyJWKS(t, "member-staff")
	// admin-auth's mint, as on a member: the token is signed with the member's own staff key.
	mint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+strings.Repeat("k", 40) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct{ Console, Subject, Name, Role string }
		_ = json.NewDecoder(req.Body).Decode(&body)
		c := policyStaffClaims(body.Role)
		c.Subject = "fed-" + body.Subject
		c.Fed = body.Console
		c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(5 * time.Minute))
		tok := r.memberStaff.sign(t, c)
		r.minted.Store(tok)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "expires_in": 300})
	}))
	t.Cleanup(mint.Close)

	memberDir := t.TempDir()
	srvCert, srvKey, memberLeaf := r.ca.issue(t, "control-plane", []string{"south"}, "", x509.ExtKeyUsageServerAuth)
	doc, _ := json.Marshal(federation.ConsoleDoc{Console: "home", ClientURI: consoleURI, Member: "south"})
	writeFiles(t, memberDir, map[string][]byte{
		federation.ServerCertFile: srvCert, federation.ServerKeyFile: srvKey,
		federation.ConsoleCAFile: r.ca.pem(), federation.ConsoleFile: doc,
	})
	keyFile := filepath.Join(t.TempDir(), "mint.key")
	writeFiles(t, filepath.Dir(keyFile), map[string][]byte{"mint.key": []byte(strings.Repeat("k", 40))})

	memberEnv := map[string]string{
		"GATEWAY_DEV_FEDERATION_LISTEN_ADDR":   "127.0.0.1:0",
		"GATEWAY_DEV_FEDERATION_MEMBER_DIR":    memberDir,
		"GATEWAY_DEV_FEDERATION_MINT_URL":      mint.URL + "/internal/federation/token",
		"GATEWAY_DEV_FEDERATION_MINT_KEY_FILE": keyFile,
		"GATEWAY_DEV_FEDERATION_MAX_ROLE":      maxRole,
	}
	m := buildFedGateway(t, r.memberStaff, upstream.URL, memberEnv)
	pub := httptest.NewServer(server.BuildPublicHandler(m.public, nil))
	t.Cleanup(pub.Close)
	r.memberPublic = pub.URL
	fl := httptest.NewUnstartedServer(server.BuildPublicHandler(m.memberOuter(), nil))
	fl.TLS = m.member.TLSConfig()
	fl.StartTLS()
	t.Cleanup(fl.Close)
	r.memberURL = fl.URL

	// --- the console ---
	r.consoleStaff = newPolicyJWKS(t, "console-staff")
	consoleUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(consoleUpstream.Close)
	r.consoleDir = t.TempDir()
	cc, ck, _ := r.ca.issue(t, "console", nil, consoleURI, x509.ExtKeyUsageClientAuth)
	members, _ := json.Marshal(federation.MembersDoc{Console: "home", Members: []federation.MemberEntry{{
		ID: "south", Label: "South", URL: fl.URL, Serials: []string{hex.EncodeToString(memberLeaf.SerialNumber.Bytes())},
	}}})
	writeFiles(t, r.consoleDir, map[string][]byte{
		federation.ClientCertFile: cc, federation.ClientKeyFile: ck, federation.CABundleFile: r.ca.pem(), federation.MembersFile: members,
	})
	for k := range memberEnv {
		t.Setenv(k, "")
	}
	c := buildFedGateway(t, r.consoleStaff, consoleUpstream.URL, map[string]string{"GATEWAY_DEV_FEDERATION_CONSOLE_DIR": r.consoleDir})
	cs := httptest.NewServer(server.BuildPublicHandler(c.public, nil))
	t.Cleanup(cs.Close)
	r.consoleURL = cs.URL
	return r
}

func buildFedGateway(t *testing.T, staff *policyJWKS, upstreamURL string, extra map[string]string) *muxes {
	t.Helper()
	routes := router.BuildRoutes()
	vars := map[string]string{
		"GATEWAY_DEV_LISTEN_ADDR":         "127.0.0.1:0",
		"GATEWAY_DEV_METRICS_ADDR":        "127.0.0.1:0",
		"GATEWAY_STAFF_JWKS_URL":          staff.srv.URL,
		"GATEWAY_STAFF_ISSUER":            policyStaffIssuer,
		"GATEWAY_STAFF_AUDIENCE":          policyStaffAudience,
		"GATEWAY_DEV_RATE_LIMIT_RPS":      "10000",
		"GATEWAY_DEV_RATE_LIMIT_BURST":    "100000",
		"GATEWAY_DEV_OPS_ADMIN_KEY_PATHS": writeRoleKeyFiles(t),
	}
	for _, r := range routes {
		vars["GATEWAY_DEV_UPSTREAM_"+strings.ToUpper(r.Upstream)+"_URL"] = upstreamURL
	}
	for k, v := range extra {
		vars[k] = v
	}
	for k, v := range vars {
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m, err := buildMuxes(ctx, cfg, routes, proxy.NewRegistry(cfg.Upstreams))
	if err != nil {
		t.Fatalf("buildMuxes: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !m.jwks.Ready(ctx) {
		if time.Now().After(deadline) {
			t.Fatal("JWKS never ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return m
}

// consoleToken is a console staff token: home role viewer, and jr as given.
func (r *fedRig) consoleToken(t *testing.T, jr map[string]string) string {
	c := policyStaffClaims("admin")
	c.Subject = "ana"
	c.Name = "Ana"
	c.JR = jr
	return r.consoleStaff.sign(t, c)
}

func do(t *testing.T, client *http.Client, method, u, token string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, u, strings.NewReader(""))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err.Error(), nil
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Code != "" {
		return res.StatusCode, e.Error.Code, res.Header
	}
	return res.StatusCode, string(body), res.Header
}

// playerDataPaths are routes of a member that carry its players' data, or its staff's: none may be
// reached across the boundary, by any method.
var playerDataPaths = []string{
	"/api/admin/session/players/p-1",
	"/api/admin/session/players/p-1/data-requests",
	"/api/admin/session/data-requests/r-1/bundle",
	"/api/admin/economy/players/p-1/wallet",
	"/api/admin/economy/journal",
	"/api/admin/economy/grants",
	"/api/admin/telemetry/crashes",
	"/api/admin/telemetry/crashes/c-1",
	"/api/admin/patch/moderation/m-1/blob",
	"/api/admin/patch/recordings",
	"/api/admin/dashboard/logs",
	"/api/admin/dashboard/logs/tail",
	"/api/admin/dashboard/audit",
	"/api/admin/ops/audit",
	"/api/admin/users",
	"/api/admin/users/u-1/jurisdictions",
	"/api/admin/auth/cli-tokens",
	"/api/admin/auth/service-accounts",
	"/api/admin/config/namespaces/players/draft",
	"/api/admin/fleet/regions",
	"/api/admin/federation",
	"/api/admin/environments",
}

func TestFederationCarriesOperationalReadsWithAMintedToken(t *testing.T) {
	r := newFedRig(t, "viewer")
	tok := r.consoleToken(t, map[string]string{"south": "viewer"})
	status, body, hdr := do(t, http.DefaultClient, http.MethodGet, r.consoleURL+"/fed/south/api/admin/dashboard/services", tok, nil)
	if status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("relayed read: %d %s", status, body)
	}
	if hdr.Get("Set-Cookie") != "" || hdr.Get("X-Otomo-Data-Class") != "versions" {
		t.Fatalf("response headers: %v", hdr)
	}
	r.mu.Lock()
	seen := r.memberSeen[len(r.memberSeen)-1]
	r.mu.Unlock()
	if seen.URL.Path != "/api/admin/dashboard/services" {
		t.Fatalf("the member's service saw %s", seen.URL.Path)
	}
	// The console's token never reaches the member's services: they see the member's own, minted for
	// this console, at the capped role, and none of the federation headers.
	auth := seen.Header.Get("Authorization")
	if auth == "Bearer "+tok || auth != "Bearer "+r.minted.Load().(string) {
		t.Fatalf("the member's service got Authorization %q", auth)
	}
	for k := range seen.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-otomo-federation") {
			t.Fatalf("a federation header reached the service: %s", k)
		}
	}
}

func TestPlayerDataNeverCrossesTheBoundary(t *testing.T) {
	r := newFedRig(t, "live_ops")
	tok := r.consoleToken(t, map[string]string{"south": "live_ops"})
	for _, p := range playerDataPaths {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
			status, code, _ := do(t, http.DefaultClient, method, r.consoleURL+"/fed/south"+p, tok, nil)
			if status != http.StatusForbidden || code != federation.CodeOutsideBoundary {
				t.Errorf("console %s %s: %d %s, want 403 %s", method, p, status, code, federation.CodeOutsideBoundary)
			}
		}
	}
	for _, p := range []string{"/api/admin/dashboard/services/../../session/players/p-1", "/api/admin/session%2fplayers", "/api/admin//session/players"} {
		if status, _, _ := do(t, http.DefaultClient, http.MethodGet, r.consoleURL+"/fed/south"+p, tok, nil); status < 400 {
			t.Errorf("console GET %s: %d", p, status)
		}
	}
	if n := r.memberHits.Load(); n != 0 {
		t.Fatalf("%d refused requests reached the member's services", n)
	}
}

// memberClient is a client holding a certificate from the console's CA: the console's own, or one
// of another shape.
func (r *fedRig) memberClient(t *testing.T, dns []string, uri string, eku x509.ExtKeyUsage) *http.Client {
	certPEM, keyPEM, _ := r.ca.issue(t, "client", dns, uri, eku)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(r.ca.cert)
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		Certificates: []tls.Certificate{pair}, RootCAs: pool, ServerName: "south", MinVersion: tls.VersionTLS13,
	}}}
}

func TestTheMemberHoldsTheBoundaryItself(t *testing.T) {
	r := newFedRig(t, "live_ops")
	console := r.memberClient(t, nil, consoleURI, x509.ExtKeyUsageClientAuth)
	asConsole := map[string]string{
		federation.HeaderConsole: "home", federation.HeaderSubject: "ana", federation.HeaderRole: "live_ops",
	}
	// A console that skipped its own check (an older one, or a compromised one) still gets nothing.
	for _, p := range playerDataPaths {
		if status, code, _ := do(t, console, http.MethodGet, r.memberURL+p, "", asConsole); status != http.StatusForbidden || code != federation.CodeOutsideBoundary {
			t.Errorf("member GET %s: %d %s", p, status, code)
		}
	}
	if n := r.memberHits.Load(); n != 0 {
		t.Fatalf("%d refused requests reached the member's services", n)
	}
	// What the console asserts is not trusted beyond its own certificate: another console's name is refused.
	other := map[string]string{federation.HeaderConsole: "elsewhere", federation.HeaderSubject: "ana", federation.HeaderRole: "viewer"}
	if status, _, _ := do(t, console, http.MethodGet, r.memberURL+"/api/admin/fleet", "", other); status != http.StatusForbidden {
		t.Errorf("another console's name: %d", status)
	}
	// And an operational read goes through.
	if status, _, _ := do(t, console, http.MethodGet, r.memberURL+"/api/admin/fleet", "", asConsole); status != http.StatusOK {
		t.Errorf("the console's own read: %d", status)
	}
}

func TestTheMemberAcceptsOnlyTheConsoleCertificate(t *testing.T) {
	r := newFedRig(t, "viewer")
	hdr := map[string]string{federation.HeaderConsole: "home", federation.HeaderSubject: "ana", federation.HeaderRole: "viewer"}
	for name, client := range map[string]*http.Client{
		// A region node's certificate from the same CA: DNS SAN, no URI.
		"a region certificate": r.memberClient(t, []string{"west-1"}, "", x509.ExtKeyUsageClientAuth),
		// Another console's.
		"another console": r.memberClient(t, nil, "urn:otomo:federation:console:elsewhere", x509.ExtKeyUsageClientAuth),
		// The console's URI on a server-only certificate (a member's own shape).
		"a server certificate": r.memberClient(t, nil, consoleURI, x509.ExtKeyUsageServerAuth),
	} {
		if status, _, _ := do(t, client, http.MethodGet, r.memberURL+"/api/admin/fleet", "", hdr); status == http.StatusOK {
			t.Errorf("%s was served", name)
		}
	}
	if n := r.memberHits.Load(); n != 0 {
		t.Fatalf("%d requests reached the member's services", n)
	}
}

func TestJurisdictionRolesDecideAtTheConsoleAndTheMemberCaps(t *testing.T) {
	r := newFedRig(t, "viewer")
	// No role in that jurisdiction, whatever the home role (admin here).
	if status, code, _ := do(t, http.DefaultClient, http.MethodGet, r.consoleURL+"/fed/south/api/admin/fleet", r.consoleToken(t, nil), nil); status != http.StatusForbidden || code != federation.CodeNoJurisdictionRole {
		t.Errorf("no jurisdiction role: %d %s", status, code)
	}
	// A role in another jurisdiction is not one here.
	if status, code, _ := do(t, http.DefaultClient, http.MethodGet, r.consoleURL+"/fed/south/api/admin/fleet", r.consoleToken(t, map[string]string{"north": "live_ops"}), nil); status != http.StatusForbidden || code != federation.CodeNoJurisdictionRole {
		t.Errorf("a role elsewhere: %d %s", status, code)
	}
	// admin is not a jurisdiction role.
	if status, code, _ := do(t, http.DefaultClient, http.MethodGet, r.consoleURL+"/fed/south/api/admin/fleet", r.consoleToken(t, map[string]string{"south": "admin"}), nil); status != http.StatusForbidden || code != federation.CodeNoJurisdictionRole {
		t.Errorf("admin as a jurisdiction role: %d %s", status, code)
	}
	// A viewer may not flip maintenance, at the console.
	viewer := r.consoleToken(t, map[string]string{"south": "viewer"})
	if status, code, _ := do(t, http.DefaultClient, http.MethodPut, r.consoleURL+"/fed/south/api/admin/ops/maintenance", viewer, nil); status != http.StatusForbidden || code != federation.CodeInsufficientRole {
		t.Errorf("viewer write: %d %s", status, code)
	}
	// live_ops passes the console, and the member's cap (viewer) refuses it.
	liveOps := r.consoleToken(t, map[string]string{"south": "live_ops"})
	if status, code, _ := do(t, http.DefaultClient, http.MethodPut, r.consoleURL+"/fed/south/api/admin/ops/maintenance", liveOps, nil); status != http.StatusForbidden || code != federation.CodeInsufficientRole {
		t.Errorf("live_ops write against a viewer cap: %d %s", status, code)
	}
	if n := r.memberHits.Load(); n != 0 {
		t.Fatalf("%d refused requests reached the member's services", n)
	}
	// An unknown member is not a host.
	if status, code, _ := do(t, http.DefaultClient, http.MethodGet, r.consoleURL+"/fed/127.0.0.1/api/admin/fleet", viewer, nil); status != http.StatusNotFound || code != federation.CodeUnknownMember {
		t.Errorf("unknown member: %d %s", status, code)
	}
	// The list shows the member and the caller's role.
	status, body, _ := do(t, http.DefaultClient, http.MethodGet, r.consoleURL+"/api/admin/federation", viewer, nil)
	if status != http.StatusOK || !strings.Contains(body, `"id":"south"`) || !strings.Contains(body, `"role":"viewer"`) {
		t.Errorf("list: %d %s", status, body)
	}
}

func TestAMintedTokenIsRefusedOnTheMembersPublicListener(t *testing.T) {
	r := newFedRig(t, "viewer")
	tok := r.consoleToken(t, map[string]string{"south": "viewer"})
	if status, _, _ := do(t, http.DefaultClient, http.MethodGet, r.consoleURL+"/fed/south/api/admin/fleet", tok, nil); status != http.StatusOK {
		t.Fatalf("relayed read: %d", status)
	}
	minted := r.minted.Load().(string)
	before := r.memberHits.Load()
	for _, p := range []string{"/api/admin/fleet", "/api/admin/session/players/p-1"} {
		if status, code, _ := do(t, http.DefaultClient, http.MethodGet, r.memberPublic+p, minted, nil); status != http.StatusUnauthorized || code != "federated_token" {
			t.Errorf("public %s with a minted token: %d %s", p, status, code)
		}
	}
	if r.memberHits.Load() != before {
		t.Fatal("a minted token was served on the public listener")
	}
}

func TestAMemberWhoseCertificateIsNoLongerListedIsNotReached(t *testing.T) {
	r := newFedRig(t, "viewer")
	// The fleet service rewrites members.json without the serial (the member re-enrolled, or was removed).
	var doc federation.MembersDoc
	raw, _ := os.ReadFile(filepath.Join(r.consoleDir, federation.MembersFile))
	_ = json.Unmarshal(raw, &doc)
	doc.Members[0].Serials = []string{"00"}
	raw, _ = json.Marshal(doc)
	writeFiles(t, r.consoleDir, map[string][]byte{federation.MembersFile: raw})
	later := time.Now().Add(time.Minute)
	_ = os.Chtimes(filepath.Join(r.consoleDir, federation.MembersFile), later, later)
	time.Sleep(5100 * time.Millisecond) // the console re-reads its directory at most every 5s

	tok := r.consoleToken(t, map[string]string{"south": "viewer"})
	if status, code, _ := do(t, http.DefaultClient, http.MethodGet, r.consoleURL+"/fed/south/api/admin/fleet", tok, nil); status != http.StatusBadGateway || code != federation.CodeMemberUnreachable {
		t.Errorf("an unlisted member certificate: %d %s", status, code)
	}
	if r.memberHits.Load() != 0 {
		t.Fatal("the request reached the member")
	}
}
