package pki

import (
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Certificates for console federation and for the hops between the hosts of one stack
// (design/48-console-federation-and-multi-host.md). Additive to the region certificates
// above: each kind has a shape the others cannot have, so a certificate of one kind is
// never accepted where another is expected.
//
//	kind                 EKU          SANs                                  issued by
//	region node          client       one DNS: the region id                fleet CA
//	member listener      server       one DNS: the member's jurisdiction    fleet CA
//	console client       client       one URI: urn:otomo:federation:console fleet CA
//	hop (one host)       server+client one URI urn:otomo:hop:<host>, DNS/IP hop CA (a separate CA)
//
// A region certificate carries no URI SAN (ValidateCSR refuses one), so it can never pass
// for a console. A member certificate is server-only, so it can never authenticate to the
// regional link or to another member as a client.

const (
	// MemberNode is the node id a member control plane's CSR names: there is one federation
	// listener per member.
	MemberNode = "control-plane"
	// DefaultMemberLifetime is a member listener certificate's validity. Longer than a region's,
	// because a member renews by enrolling again with a new token (design/48 §4.4).
	DefaultMemberLifetime = 90 * 24 * time.Hour
	// MaxMemberLifetime bounds FLEET_FEDERATION_CERT_LIFETIME.
	MaxMemberLifetime = 365 * 24 * time.Hour
	// ConsoleClientLifetime is the console's own client certificate. The fleet service re-issues
	// it at two thirds of its life, so a restart is never needed for it.
	ConsoleClientLifetime = 7 * 24 * time.Hour

	consoleURIPrefix = "urn:otomo:federation:console:"
	hopURIPrefix     = "urn:otomo:hop:"
)

// ConsoleURI is the URI SAN of the console certificate of jurisdiction.
func ConsoleURI(jurisdiction string) string { return consoleURIPrefix + jurisdiction }

// HopURI is the URI SAN of the hop certificate of one host.
func HopURI(host string) string { return hopURIPrefix + host }

// IssueMemberServer signs a member control plane's federation listener certificate over csr's
// key. The CSR must name MemberNode as its CN and the member's id as its only DNS SAN, the shape
// ValidateCSR checks; the certificate is valid for server authentication only.
func (ca *CA) IssueMemberServer(csr *x509.CertificateRequest, jurisdiction, member string, lifetime time.Duration, now time.Time) (*x509.Certificate, error) {
	id := Identity{Jurisdiction: jurisdiction, Region: member, Node: MemberNode}
	if err := id.Validate(); err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: mustSerial(),
		Subject:      pkix.Name{CommonName: MemberNode, Organization: []string{jurisdiction}},
		DNSNames:     []string{member},
		NotBefore:    now.Add(-Backdate),
		NotAfter:     ca.clamp(now.Add(lifetime)),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, csr.PublicKey, ca.key)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

// IssueConsoleClient generates a fresh key and signs the console's client certificate for
// jurisdiction: client authentication only, and a single URI SAN, ConsoleURI(jurisdiction).
func (ca *CA) IssueConsoleClient(jurisdiction string, lifetime time.Duration, now time.Time) (crypto.Signer, *x509.Certificate, error) {
	if !ValidID(jurisdiction) {
		return nil, nil, fmt.Errorf("bad jurisdiction %q", jurisdiction)
	}
	u, _ := url.Parse(ConsoleURI(jurisdiction))
	return ca.issueKeyPair(&x509.Certificate{
		Subject:     pkix.Name{CommonName: "console", Organization: []string{jurisdiction}},
		URIs:        []*url.URL{u},
		NotBefore:   now.Add(-Backdate),
		NotAfter:    ca.clamp(now.Add(lifetime)),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
}

// ConsoleOf returns the jurisdiction a console client certificate names, or an error when the
// certificate is not one: exactly one URI SAN with the console prefix, no DNS, IP or e-mail SAN,
// and client authentication among its usages.
func ConsoleOf(cert *x509.Certificate) (string, error) {
	if len(cert.URIs) != 1 || len(cert.DNSNames) != 0 || len(cert.IPAddresses) != 0 || len(cert.EmailAddresses) != 0 {
		return "", errors.New("not a console certificate: want exactly one URI SAN and no other")
	}
	j, ok := strings.CutPrefix(cert.URIs[0].String(), consoleURIPrefix)
	if !ok || !ValidID(j) {
		return "", errors.New("not a console certificate: its URI SAN is not " + consoleURIPrefix + "<jurisdiction>")
	}
	if !hasUsage(cert, x509.ExtKeyUsageClientAuth) {
		return "", errors.New("not a console certificate: it is not for client authentication")
	}
	return j, nil
}

// IssueHop generates a fresh key and signs the hop certificate of one host of a stack: valid for
// both server and client authentication (each host's hop both accepts and makes calls), with the
// URI SAN HopURI(host) that names it, and a DNS or IP SAN for each of addrs (its WireGuard
// address, normally).
func (ca *CA) IssueHop(host string, addrs []string, lifetime time.Duration, now time.Time) (crypto.Signer, *x509.Certificate, error) {
	if !ValidID(host) {
		return nil, nil, fmt.Errorf("bad host name %q: 1-32 lowercase letters, digits and dashes", host)
	}
	u, _ := url.Parse(HopURI(host))
	tmpl := &x509.Certificate{
		Subject:     pkix.Name{CommonName: host, Organization: []string{"otomo hop"}},
		URIs:        []*url.URL{u},
		NotBefore:   now.Add(-Backdate),
		NotAfter:    ca.clamp(now.Add(lifetime)),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	addHosts(tmpl, append([]string{host}, addrs...))
	return ca.issueKeyPair(tmpl)
}

// HopOf returns the host a hop certificate names.
func HopOf(cert *x509.Certificate) (string, error) {
	var host string
	for _, u := range cert.URIs {
		if h, ok := strings.CutPrefix(u.String(), hopURIPrefix); ok {
			if host != "" {
				return "", errors.New("not a hop certificate: it names more than one host")
			}
			host = h
		}
	}
	if !ValidID(host) || len(cert.URIs) != 1 {
		return "", errors.New("not a hop certificate: want exactly one URI SAN " + hopURIPrefix + "<host>")
	}
	return host, nil
}

func (ca *CA) issueKeyPair(tmpl *x509.Certificate) (crypto.Signer, *x509.Certificate, error) {
	key, err := NewNodeKey()
	if err != nil {
		return nil, nil, err
	}
	tmpl.SerialNumber = mustSerial()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, key.Public(), ca.key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	return key, cert, nil
}

// clamp keeps a certificate inside its CA's own validity.
func (ca *CA) clamp(notAfter time.Time) time.Time {
	if notAfter.After(ca.Cert.NotAfter) {
		return ca.Cert.NotAfter
	}
	return notAfter
}

func hasUsage(cert *x509.Certificate, want x509.ExtKeyUsage) bool {
	for _, u := range cert.ExtKeyUsage {
		if u == want || u == x509.ExtKeyUsageAny {
			return true
		}
	}
	return false
}
