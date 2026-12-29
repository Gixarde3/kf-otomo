// Package pki is the control plane's small certificate authority for its regions
// (design/40-regions-and-topology.md §5).
//
// It does four things and nothing else: it loads (or generates) one CA key and
// certificate, it checks a region's certificate signing request, it signs a short-lived
// client certificate for that region, and it signs the link listener's own server
// certificate. Everything is crypto/x509 and crypto/tls from the standard library.
//
// # What a region certificate says
//
// A region certificate names exactly one node of exactly one region:
//
//	Subject CN            the node id (one host of the region, e.g. "node-1")
//	Subject O             the jurisdiction id
//	DNS SAN (exactly one) the region id
//	ExtKeyUsage           client authentication only
//
// The control plane never trusts these fields alone: the link listener looks every
// presented certificate up by serial number, so a removed region or a revoked node is
// refused even while its certificate is still inside its validity window. The fields
// exist so that the certificate, read on its own (in a log line, by an operator with
// openssl), says what it is for.
//
// # Clock skew
//
// Every certificate is valid from Backdate before the moment it was signed, so a region
// whose clock runs a few minutes behind the control plane can use a certificate the
// moment it receives it. Renewal is scheduled from the certificate's own validity
// window (RenewAt), not from the region's wall clock alone; the agent also corrects its
// clock by the server time each heartbeat returns.
package pki

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	// Backdate is how long before its signing time a certificate becomes valid: the
	// clock-skew allowance (package comment).
	Backdate = 5 * time.Minute
	// DefaultClientLifetime is a region certificate's validity: short, so that a key
	// that leaks without anyone noticing stops working within a week on its own.
	DefaultClientLifetime = 7 * 24 * time.Hour
	// MinClientLifetime and MaxClientLifetime bound FLEET_CERT_LIFETIME.
	MinClientLifetime = time.Hour
	MaxClientLifetime = 30 * 24 * time.Hour
	// ServerLifetime is the link listener's own certificate. It is re-signed in memory
	// long before it expires (Server.Certificate), so a restart is never needed for it.
	ServerLifetime = 7 * 24 * time.Hour
	// CALifetime is what GenerateCA gives a new CA.
	CALifetime = 10 * 365 * 24 * time.Hour
	// MinRSABits is the smallest RSA key a region may present. ECDSA P-256 and P-384 and
	// Ed25519 are accepted too; the agent itself always uses P-256.
	MinRSABits = 3072

	// CertFile and KeyFile are the names GenerateCA writes in its directory.
	CertFile = "ca.crt"
	KeyFile  = "ca.key"

	privatePerms = fs.FileMode(0o600)
	publicPerms  = fs.FileMode(0o644)
)

// idPattern is the shape of a jurisdiction, region or node id: what ALLOCATOR_REGION
// already accepts (lowercase letters, digits and dashes), so a region id can be
// stamped on a connection descriptor unchanged. It is also a valid DNS label, which is
// what lets the region id be a DNS SAN.
var idPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)

// ValidID reports whether s is a usable jurisdiction, region or node id.
func ValidID(s string) bool { return idPattern.MatchString(s) }

// Identity is who a region certificate names.
type Identity struct {
	Jurisdiction string `json:"jurisdiction"`
	Region       string `json:"region"`
	Node         string `json:"node"`
}

func (id Identity) String() string {
	return id.Jurisdiction + "/" + id.Region + "/" + id.Node
}

// Validate checks every field's shape.
func (id Identity) Validate() error {
	var bad []string
	for _, f := range []struct{ name, v string }{
		{"jurisdiction", id.Jurisdiction}, {"region", id.Region}, {"node", id.Node},
	} {
		if !ValidID(f.v) {
			bad = append(bad, fmt.Sprintf("%s %q is not 1-32 lowercase letters, digits and dashes", f.name, f.v))
		}
	}
	if len(bad) > 0 {
		return errors.New(strings.Join(bad, "; "))
	}
	return nil
}

// CA is the loaded authority. Safe for concurrent use: nothing in it changes after load.
type CA struct {
	Cert *x509.Certificate
	key  crypto.Signer
	// bundle is every CA certificate a region should trust, this one first: during a CA
	// rotation it also carries the previous one (FLEET_CA_EXTRA_BUNDLE_FILE), so regions
	// enrolled under either keep working.
	bundle []*x509.Certificate
	pool   *x509.CertPool
}

// ErrExists is returned by GenerateCA when the directory already holds a CA.
var ErrExists = errors.New("a CA already exists here")

// GenerateCA writes a new ECDSA P-256 CA key (PKCS#8 PEM, 0600) and its self-signed
// certificate into dir, and refuses to overwrite either file. name is the subject CN,
// normally "otomo fleet CA <jurisdiction>".
func GenerateCA(dir, name string, now time.Time) error {
	keyPath, certPath := filepath.Join(dir, KeyFile), filepath.Join(dir, CertFile)
	for _, p := range []string{keyPath, certPath} {
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("%s: %w", p, ErrExists)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          mustSerial(),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-Backdate),
		NotAfter:              now.Add(CALifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := writeExclusive(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), privatePerms); err != nil {
		return err
	}
	return writeExclusive(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), publicPerms)
}

func writeExclusive(path string, data []byte, perm fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}

// LoadCA reads the CA certificate and key. The key file must not be readable by group
// or other (the repository's key-file rule, as for the allocator's signing key; not
// checked on Windows, which has no such bits), must be PKCS#8, and must be the private
// half of the certificate, which must be a CA. extraBundle, when not "", is a PEM file
// of further CA certificates regions should trust (a CA rotation's previous CA).
func LoadCA(certPath, keyPath, extraBundle string) (*CA, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("read the CA certificate: %w", err)
	}
	certs, err := ParseCertificates(certPEM)
	if err != nil || len(certs) != 1 {
		return nil, fmt.Errorf("%s: want exactly one PEM certificate", certPath)
	}
	cert := certs[0]
	if !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, fmt.Errorf("%s: the certificate is not a CA (basicConstraints CA:TRUE and keyCertSign are required)", certPath)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		return nil, fmt.Errorf("stat the CA key: %w", err)
	}
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm&0o077 != 0 {
		return nil, fmt.Errorf("%s: mode %04o is readable by group or other, want %04o", keyPath, perm, privatePerms)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read the CA key: %w", err)
	}
	key, err := ParsePrivateKey(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keyPath, err)
	}
	if !samePublic(key.Public(), cert.PublicKey) {
		return nil, fmt.Errorf("%s is not the private key of %s", keyPath, certPath)
	}
	bundle := []*x509.Certificate{cert}
	if extraBundle != "" {
		raw, err := os.ReadFile(extraBundle)
		if err != nil {
			return nil, fmt.Errorf("read the extra CA bundle: %w", err)
		}
		extra, err := ParseCertificates(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", extraBundle, err)
		}
		for _, c := range extra {
			if !c.IsCA {
				return nil, fmt.Errorf("%s: %q is not a CA certificate", extraBundle, c.Subject.CommonName)
			}
			if !c.Equal(cert) {
				bundle = append(bundle, c)
			}
		}
	}
	return newCA(cert, key, bundle), nil
}

// NewEphemeralCA returns a CA that exists only in memory. Tests use it.
func NewEphemeralCA(name string, now time.Time) (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: mustSerial(), Subject: pkix.Name{CommonName: name},
		NotBefore: now.Add(-Backdate), NotAfter: now.Add(CALifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return newCA(cert, key, []*x509.Certificate{cert}), nil
}

func newCA(cert *x509.Certificate, key crypto.Signer, bundle []*x509.Certificate) *CA {
	pool := x509.NewCertPool()
	for _, c := range bundle {
		pool.AddCert(c)
	}
	return &CA{Cert: cert, key: key, bundle: bundle, pool: pool}
}

// Pool is the set of CA certificates a client certificate may chain to.
func (ca *CA) Pool() *x509.CertPool { return ca.pool }

// BundlePEM is every trusted CA certificate as PEM, this CA first.
func (ca *CA) BundlePEM() []byte {
	var b bytes.Buffer
	for _, c := range ca.bundle {
		_ = pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
	}
	return b.Bytes()
}

// Pin is this CA's pin: what an enrolment token carries so that a region can tell, on
// its first connection, that it is talking to its own control plane.
func (ca *CA) Pin() string { return PinOf(ca.Cert) }

// PinOf is "sha256:" and the unpadded base64url SHA-256 of the certificate's
// SubjectPublicKeyInfo. The public key rather than the whole certificate, so that a
// CA re-issued over the same key (a longer validity, say) keeps its pin.
func PinOf(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return "sha256:" + base64.RawURLEncoding.EncodeToString(sum[:])
}

// ValidateCSR parses a PEM or DER certificate signing request and checks it is fit to
// be signed for want: a valid self-signature, an accepted key type and size, the
// subject CN equal to the node id, and exactly one SAN, a DNS name equal to the region
// id. Anything else in it (IP, URI or e-mail SANs, a second DNS name) is a refusal,
// not something silently dropped: what a region asks for and what it gets are equal.
func ValidateCSR(raw []byte, want Identity) (*x509.CertificateRequest, error) {
	if err := want.Validate(); err != nil {
		return nil, err
	}
	der := raw
	if block, _ := pem.Decode(raw); block != nil {
		if block.Type != "CERTIFICATE REQUEST" {
			return nil, fmt.Errorf("the PEM block is %q, want CERTIFICATE REQUEST", block.Type)
		}
		der = block.Bytes
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, fmt.Errorf("parse the CSR: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("the CSR's signature does not verify: %w", err)
	}
	if err := CheckPublicKey(csr.PublicKey); err != nil {
		return nil, err
	}
	if csr.Subject.CommonName != want.Node {
		return nil, fmt.Errorf("the CSR's common name is %q, want the node id %q", csr.Subject.CommonName, want.Node)
	}
	if len(csr.IPAddresses) > 0 || len(csr.URIs) > 0 || len(csr.EmailAddresses) > 0 {
		return nil, errors.New("the CSR may name only the region id as a DNS SAN; it has IP, URI or e-mail SANs")
	}
	if len(csr.DNSNames) != 1 || csr.DNSNames[0] != want.Region {
		return nil, fmt.Errorf("the CSR's DNS SANs are %q, want exactly the region id %q", csr.DNSNames, want.Region)
	}
	return csr, nil
}

// CheckPublicKey accepts ECDSA P-256 and P-384, Ed25519, and RSA of at least MinRSABits.
func CheckPublicKey(pub any) error {
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() && k.Curve != elliptic.P384() {
			return fmt.Errorf("ECDSA curve %s is not accepted; use P-256 or P-384", k.Curve.Params().Name)
		}
	case ed25519.PublicKey:
	case *rsa.PublicKey:
		if k.N.BitLen() < MinRSABits {
			return fmt.Errorf("an RSA key of %d bits is too small; at least %d are required", k.N.BitLen(), MinRSABits)
		}
	default:
		return fmt.Errorf("key type %T is not accepted; use ECDSA P-256 or P-384, Ed25519 or RSA", pub)
	}
	return nil
}

// IssueClient signs a region client certificate for id over csr's key, valid from
// now-Backdate for lifetime. csr must have passed ValidateCSR for the same id.
func (ca *CA) IssueClient(csr *x509.CertificateRequest, id Identity, lifetime time.Duration, now time.Time) (*x509.Certificate, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	notAfter := now.Add(lifetime)
	if notAfter.After(ca.Cert.NotAfter) {
		// A certificate cannot outlive the CA that signed it; issuing one that claims to
		// would make every verifier refuse it on the CA's last day instead.
		notAfter = ca.Cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: mustSerial(),
		Subject:      pkix.Name{CommonName: id.Node, Organization: []string{id.Jurisdiction}},
		DNSNames:     []string{id.Region},
		NotBefore:    now.Add(-Backdate),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, csr.PublicKey, ca.key)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

// IssueServer generates a fresh P-256 key and signs the link listener's certificate
// for hosts (DNS names or IP addresses), valid from now-Backdate for ServerLifetime.
// The returned tls.Certificate's chain carries the CA certificate after the leaf, so a
// region enrolling with only a pin can find the CA in what the server presents.
func (ca *CA) IssueServer(hosts []string, now time.Time) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: mustSerial(),
		Subject:      pkix.Name{CommonName: "otomo fleet link"},
		NotBefore:    now.Add(-Backdate),
		NotAfter:     now.Add(ServerLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	addHosts(tmpl, hosts)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, &key.PublicKey, ca.key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der, ca.Cert.Raw}, PrivateKey: key, Leaf: leaf}, nil
}

// IdentityOf reads the identity a region certificate names, and refuses a certificate
// that does not have the shape IssueClient gives one.
func IdentityOf(cert *x509.Certificate) (Identity, error) {
	if len(cert.Subject.Organization) != 1 || len(cert.DNSNames) != 1 {
		return Identity{}, errors.New("not a region certificate: want one organization and one DNS SAN")
	}
	id := Identity{Jurisdiction: cert.Subject.Organization[0], Region: cert.DNSNames[0], Node: cert.Subject.CommonName}
	return id, id.Validate()
}

// RenewAt is when a certificate should be replaced: two thirds of the way through its
// validity window, counted from NotBefore.
func RenewAt(cert *x509.Certificate) time.Time {
	life := cert.NotAfter.Sub(cert.NotBefore)
	return cert.NotBefore.Add(life * 2 / 3)
}

// SerialHex is a certificate serial as lowercase hex, the form the store keys it by.
func SerialHex(cert *x509.Certificate) string { return hex.EncodeToString(cert.SerialNumber.Bytes()) }

// EncodeCertificate is one certificate as PEM.
func EncodeCertificate(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

// ParseCertificates reads every CERTIFICATE block in raw, and fails on none or on any
// other block type.
func ParseCertificates(raw []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for {
		var block *pem.Block
		block, raw = pem.Decode(raw)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("unexpected PEM block %q", block.Type)
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("no PEM certificate found")
	}
	return out, nil
}

// ParsePrivateKey reads one PKCS#8 "PRIVATE KEY" PEM block.
func ParsePrivateKey(raw []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("want one PKCS#8 PEM block of type PRIVATE KEY")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("key type %T cannot sign", k)
	}
	return s, nil
}

// EncodePrivateKey is key as a PKCS#8 PEM block.
func EncodePrivateKey(key crypto.Signer) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// NewNodeKey is the key the agent generates for each certificate: ECDSA P-256.
func NewNodeKey() (crypto.Signer, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

// NewCSR builds the request ValidateCSR accepts for id, signed by key, as PEM.
func NewCSR(key crypto.Signer, id Identity) ([]byte, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: id.Node, Organization: []string{id.Jurisdiction}},
		DNSNames: []string{id.Region},
	}, key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

func samePublic(a, b any) bool {
	type equaler interface{ Equal(crypto.PublicKey) bool }
	e, ok := a.(equaler)
	return ok && e.Equal(b)
}

func mustSerial() *big.Int {
	// 128 random bits, top bit clear so the DER integer is positive and 16 bytes.
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		panic(err)
	}
	return n.Add(n, big.NewInt(1))
}

// addHosts puts each host on tmpl as an IP SAN when it parses as one and as a DNS SAN
// otherwise.
func addHosts(tmpl *x509.Certificate, hosts []string) {
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else if h != "" {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
}

// CSRCommonName parses a PEM or DER CSR and returns its subject CN, which must be a
// valid id. It checks nothing else: ValidateCSR is the full check.
func CSRCommonName(raw []byte) (string, error) {
	der := raw
	if block, _ := pem.Decode(raw); block != nil {
		der = block.Bytes
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return "", fmt.Errorf("parse the CSR: %w", err)
	}
	if !ValidID(csr.Subject.CommonName) {
		return "", fmt.Errorf("the CSR's common name %q is not a node id (1-32 lowercase letters, digits and dashes)", csr.Subject.CommonName)
	}
	return csr.Subject.CommonName, nil
}
