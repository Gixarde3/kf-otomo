package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

var id = Identity{Jurisdiction: "core", Region: "west-1", Node: "node-1"}

func csrFor(t *testing.T, key crypto.Signer, tmpl *x509.CertificateRequest) []byte {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func goodTmpl() *x509.CertificateRequest {
	return &x509.CertificateRequest{Subject: pkix.Name{CommonName: id.Node}, DNSNames: []string{id.Region}}
}

func TestValidateCSRAcceptsTheAgentsOwnRequest(t *testing.T) {
	key, _ := NewNodeKey()
	raw, err := NewCSR(key, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateCSR(raw, id); err != nil {
		t.Fatalf("ValidateCSR: %v", err)
	}
	// DER works as well as PEM.
	block, _ := pem.Decode(raw)
	if _, err := ValidateCSR(block.Bytes, id); err != nil {
		t.Fatalf("ValidateCSR(DER): %v", err)
	}
}

func TestValidateCSRKeyTypesAndSizes(t *testing.T) {
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	p521, _ := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	rsa2048, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsa3072, _ := rsa.GenerateKey(rand.Reader, 3072)
	cases := []struct {
		name string
		key  crypto.Signer
		ok   bool
	}{
		{"ecdsa p256", p256, true},
		{"ecdsa p384", p384, true},
		{"ecdsa p521", p521, false},
		{"ed25519", ed, true},
		{"rsa 2048", rsa2048, false},
		{"rsa 3072", rsa3072, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ValidateCSR(csrFor(t, c.key, goodTmpl()), id)
			if (err == nil) != c.ok {
				t.Fatalf("ValidateCSR: %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestValidateCSRSubjectAndSANs(t *testing.T) {
	key, _ := NewNodeKey()
	u, _ := url.Parse("spiffe://x/y")
	cases := map[string]*x509.CertificateRequest{
		"wrong CN":            {Subject: pkix.Name{CommonName: "node-2"}, DNSNames: []string{id.Region}},
		"no SAN":              {Subject: pkix.Name{CommonName: id.Node}},
		"SAN of other region": {Subject: pkix.Name{CommonName: id.Node}, DNSNames: []string{"east-1"}},
		"two DNS SANs":        {Subject: pkix.Name{CommonName: id.Node}, DNSNames: []string{id.Region, "extra"}},
		"an IP SAN":           {Subject: pkix.Name{CommonName: id.Node}, DNSNames: []string{id.Region}, IPAddresses: []net.IP{net.ParseIP("203.0.113.10")}},
		"a URI SAN":           {Subject: pkix.Name{CommonName: id.Node}, DNSNames: []string{id.Region}, URIs: []*url.URL{u}},
		"an e-mail SAN":       {Subject: pkix.Name{CommonName: id.Node}, DNSNames: []string{id.Region}, EmailAddresses: []string{"you@play.example.com"}},
	}
	for name, tmpl := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ValidateCSR(csrFor(t, key, tmpl), id); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestValidateCSRRefusesABrokenSignatureAndGarbage(t *testing.T) {
	key, _ := NewNodeKey()
	raw := csrFor(t, key, goodTmpl())
	block, _ := pem.Decode(raw)
	der := append([]byte(nil), block.Bytes...)
	der[len(der)-3] ^= 0xff // inside the signature
	if _, err := ValidateCSR(der, id); err == nil {
		t.Fatal("accepted a CSR whose signature was altered")
	}
	if _, err := ValidateCSR([]byte("not a csr"), id); err == nil {
		t.Fatal("accepted garbage")
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes})
	if _, err := ValidateCSR(cert, id); err == nil {
		t.Fatal("accepted a PEM block of the wrong type")
	}
}

func TestIssuedClientCertificate(t *testing.T) {
	ca, err := NewEphemeralCA("test CA", now)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := NewNodeKey()
	raw, _ := NewCSR(key, id)
	csr, err := ValidateCSR(raw, id)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.IssueClient(csr, id, DefaultClientLifetime, now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := IdentityOf(cert)
	if err != nil || got != id {
		t.Fatalf("IdentityOf = %v, %v", got, err)
	}
	if !cert.NotBefore.Equal(now.Add(-Backdate)) || !cert.NotAfter.Equal(now.Add(DefaultClientLifetime)) {
		t.Fatalf("validity %v..%v", cert.NotBefore, cert.NotAfter)
	}
	// It is a client certificate and only that: it cannot be used to serve TLS.
	if _, err := cert.Verify(x509.VerifyOptions{Roots: ca.Pool(), CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("does not verify as a client certificate: %v", err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: ca.Pool(), CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
		t.Fatal("a region certificate verified as a server certificate")
	}
	// Renewal is due at two thirds of the window, counted from NotBefore.
	life := cert.NotAfter.Sub(cert.NotBefore)
	if want := cert.NotBefore.Add(life * 2 / 3); !RenewAt(cert).Equal(want) {
		t.Fatalf("RenewAt = %v, want %v", RenewAt(cert), want)
	}
}

func TestClockSkewWithinTheBackdateIsAccepted(t *testing.T) {
	ca, _ := NewEphemeralCA("test CA", now)
	key, _ := NewNodeKey()
	raw, _ := NewCSR(key, id)
	csr, _ := ValidateCSR(raw, id)
	cert, _ := ca.IssueClient(csr, id, DefaultClientLifetime, now)
	verify := func(at time.Time) error {
		_, err := cert.Verify(x509.VerifyOptions{Roots: ca.Pool(), CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		return err
	}
	// A verifier whose clock is 4 minutes behind the CA's accepts the certificate at once.
	if err := verify(now.Add(-4 * time.Minute)); err != nil {
		t.Fatalf("4 minutes of skew: %v", err)
	}
	// Beyond the backdate the certificate is not yet valid: skew that large is a clock to fix.
	if err := verify(now.Add(-Backdate - time.Minute)); err == nil {
		t.Fatal("accepted a certificate from before its backdated start")
	}
	if err := verify(cert.NotAfter.Add(time.Second)); err == nil {
		t.Fatal("accepted an expired certificate")
	}
}

func TestIssueClientNeverOutlivesTheCA(t *testing.T) {
	ca, _ := NewEphemeralCA("test CA", now)
	key, _ := NewNodeKey()
	raw, _ := NewCSR(key, id)
	csr, _ := ValidateCSR(raw, id)
	late := ca.Cert.NotAfter.Add(-time.Hour)
	cert, err := ca.IssueClient(csr, id, DefaultClientLifetime, late)
	if err != nil {
		t.Fatal(err)
	}
	if cert.NotAfter.After(ca.Cert.NotAfter) {
		t.Fatalf("NotAfter %v is past the CA's %v", cert.NotAfter, ca.Cert.NotAfter)
	}
}

func TestServerCertificateCarriesTheCAForPinning(t *testing.T) {
	ca, _ := NewEphemeralCA("test CA", now)
	c, err := ca.IssueServer([]string{"play.example.com", "203.0.113.10"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Certificate) != 2 {
		t.Fatalf("chain has %d certificates, want leaf and CA", len(c.Certificate))
	}
	caCert, _ := x509.ParseCertificate(c.Certificate[1])
	if PinOf(caCert) != ca.Pin() {
		t.Fatal("the chain's CA does not match the pin")
	}
	for _, host := range []string{"play.example.com", "203.0.113.10"} {
		if _, err := c.Leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: ca.Pool(), CurrentTime: now}); err != nil {
			t.Fatalf("%s: %v", host, err)
		}
	}
}

func TestGenerateAndLoadCA(t *testing.T) {
	dir := t.TempDir()
	if err := GenerateCA(dir, "otomo fleet CA core", now); err != nil {
		t.Fatal(err)
	}
	if err := GenerateCA(dir, "again", now); !errors.Is(err, ErrExists) {
		t.Fatalf("second GenerateCA: %v, want ErrExists", err)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(filepath.Join(dir, KeyFile))
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("key mode %04o, want 0600", info.Mode().Perm())
		}
	}
	ca, err := LoadCA(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile), "")
	if err != nil {
		t.Fatalf("LoadCA: %v", err)
	}
	if !strings.HasPrefix(ca.Pin(), "sha256:") || len(ca.Pin()) != 50 {
		t.Fatalf("pin %q", ca.Pin())
	}

	// A previous CA in the extra bundle is trusted too, and appears in the bundle.
	old := t.TempDir()
	if err := GenerateCA(old, "previous", now); err != nil {
		t.Fatal(err)
	}
	withOld, err := LoadCA(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile), filepath.Join(old, CertFile))
	if err != nil {
		t.Fatal(err)
	}
	certs, _ := ParseCertificates(withOld.BundlePEM())
	if len(certs) != 2 || !certs[0].Equal(ca.Cert) {
		t.Fatalf("bundle has %d certificates", len(certs))
	}
}

func TestLoadCARefusesMismatchedOrLooseKeys(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	_ = GenerateCA(a, "a", now)
	_ = GenerateCA(b, "b", now)
	if _, err := LoadCA(filepath.Join(a, CertFile), filepath.Join(b, KeyFile), ""); err == nil {
		t.Fatal("accepted another CA's key")
	}
	if runtime.GOOS == "windows" {
		t.Skip("no group or other permission bits on Windows")
	}
	if err := os.Chmod(filepath.Join(a, KeyFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCA(filepath.Join(a, CertFile), filepath.Join(a, KeyFile), ""); err == nil || !strings.Contains(err.Error(), "readable by group or other") {
		t.Fatalf("loose key: %v", err)
	}
}

func TestLoadCARefusesALeafCertificate(t *testing.T) {
	ca, _ := NewEphemeralCA("test CA", now)
	dir := t.TempDir()
	srv, _ := ca.IssueServer([]string{"play.example.com"}, now)
	_ = os.WriteFile(filepath.Join(dir, CertFile), EncodeCertificate(srv.Leaf), 0o644)
	keyPEM, _ := EncodePrivateKey(srv.PrivateKey.(crypto.Signer))
	_ = os.WriteFile(filepath.Join(dir, KeyFile), keyPEM, 0o600)
	if _, err := LoadCA(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile), ""); err == nil {
		t.Fatal("accepted a server certificate as the CA")
	}
}

func TestValidID(t *testing.T) {
	for _, ok := range []string{"a", "west-1", "eu-central-2", strings.Repeat("a", 32)} {
		if !ValidID(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "-a", "a-", "West", "a_b", "a.b", strings.Repeat("a", 33)} {
		if ValidID(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
