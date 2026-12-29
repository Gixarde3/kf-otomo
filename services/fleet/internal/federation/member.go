package federation

import (
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// FederateConfig is what `fleet federate` needs on a member control plane.
type FederateConfig struct {
	Token string
	// ControlURL overrides the console's link address the token carries.
	ControlURL string
	// Member, when set, must equal the token's member id: a guard against pasting the token of
	// another member.
	Member string
	// Dir receives server.key (0600), server.crt, console-ca.crt and console.json.
	Dir     string
	Timeout time.Duration
	Now     func() time.Time
	// Dial replaces the network dialler (tests).
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Federate enrols this control plane with a console: it generates a key, checks the console's link
// against the CA pin the token carries before sending the token, and writes what this stack's
// gateway_dev needs to run its federation listener.
func Federate(ctx context.Context, cfg FederateConfig) (ConsoleDoc, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	tok, err := token.ParseFederation(cfg.Token)
	if err != nil {
		return ConsoleDoc{}, err
	}
	if cfg.Member != "" && cfg.Member != tok.Region {
		return ConsoleDoc{}, fmt.Errorf("the federation token is for member %q, but this control plane is %q", tok.Region, cfg.Member)
	}
	controlURL := cfg.ControlURL
	if controlURL == "" {
		controlURL = tok.URL
	}
	u, err := url.Parse(controlURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return ConsoleDoc{}, fmt.Errorf("the console's link address %q is not https://host:port (set -control-url)", controlURL)
	}
	if err := checkPrivateDir(cfg.Dir); err != nil {
		return ConsoleDoc{}, err
	}
	id := pki.Identity{Jurisdiction: tok.Jurisdiction, Region: tok.Region, Node: pki.MemberNode}
	key, err := pki.NewNodeKey()
	if err != nil {
		return ConsoleDoc{}, err
	}
	csr, err := pki.NewCSR(key, id)
	if err != nil {
		return ConsoleDoc{}, err
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:            tls.VersionTLS13,
			InsecureSkipVerify:    true, //nolint:gosec // replaced by VerifyPinned
			VerifyPeerCertificate: VerifyPinned(tok.Pin, u.Hostname(), cfg.Now),
		},
		TLSHandshakeTimeout: cfg.Timeout,
	}
	if cfg.Dial != nil {
		tr.DialContext = cfg.Dial
	}
	client := &http.Client{Transport: tr, Timeout: cfg.Timeout}
	raw, _ := json.Marshal(EnrollRequest{Token: tok.EncodeFederation(), CSR: string(csr)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, controlURL+EnrollPath, bytes.NewReader(raw))
	if err != nil {
		return ConsoleDoc{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return ConsoleDoc{}, fmt.Errorf("enrol with the console: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return ConsoleDoc{}, err
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return ConsoleDoc{}, fmt.Errorf("the console refused the enrolment: %d %s: %s", res.StatusCode, e.Error.Code, e.Error.Message)
	}
	var resp EnrollResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return ConsoleDoc{}, err
	}
	doc, err := checkEnrollResponse(resp, key.Public(), tok, cfg.Now())
	if err != nil {
		return ConsoleDoc{}, err
	}
	keyPEM, err := pki.EncodePrivateKey(key)
	if err != nil {
		return ConsoleDoc{}, err
	}
	docRaw, _ := json.MarshalIndent(doc, "", "  ")
	for _, f := range []struct {
		name string
		data []byte
		perm uint32
	}{
		{ServerKeyFile, keyPEM, 0o600},
		{ServerCertFile, []byte(resp.Certificate), 0o644},
		{ConsoleCAFile, []byte(resp.CABundle), 0o644},
		{ConsoleFile, append(docRaw, '\n'), 0o644},
	} {
		if err := writeAtomic(cfg.Dir, f.name, f.data, osMode(f.perm)); err != nil {
			return ConsoleDoc{}, fmt.Errorf("write %s: %w", f.name, err)
		}
	}
	return doc, nil
}

// checkEnrollResponse holds the console's answer to what was asked: a listener certificate over
// this key, for this member, chaining to the pinned CA, and a console identity that matches the
// token's.
func checkEnrollResponse(resp EnrollResponse, pub any, tok token.Token, now time.Time) (ConsoleDoc, error) {
	certs, err := pki.ParseCertificates([]byte(resp.Certificate))
	if err != nil {
		return ConsoleDoc{}, fmt.Errorf("the console's certificate: %w", err)
	}
	leaf := certs[0]
	type equaler interface{ Equal(x crypto.PublicKey) bool }
	if e, ok := leaf.PublicKey.(equaler); !ok || !e.Equal(pub) {
		return ConsoleDoc{}, errors.New("the console issued a certificate for another key")
	}
	bundle, err := pki.ParseCertificates([]byte(resp.CABundle))
	if err != nil {
		return ConsoleDoc{}, fmt.Errorf("the console's CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	pinned := false
	for _, c := range bundle {
		pool.AddCert(c)
		if pki.PinOf(c) == tok.Pin {
			pinned = true
		}
	}
	if !pinned {
		return ConsoleDoc{}, errors.New("the console's CA bundle does not contain the CA the token pins")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: tok.Region, Roots: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return ConsoleDoc{}, fmt.Errorf("the console's certificate does not verify for %s: %w", tok.Region, err)
	}
	if resp.Console != tok.Jurisdiction || resp.ClientURI != pki.ConsoleURI(tok.Jurisdiction) || resp.Member != tok.Region {
		return ConsoleDoc{}, errors.New("the console's answer names another console or member than the token")
	}
	return ConsoleDoc{Console: resp.Console, ClientURI: resp.ClientURI, Member: resp.Member, NotAfter: leaf.NotAfter}, nil
}

// VerifyPinned accepts a server chain only if it contains a CA certificate whose pin is pin and the
// leaf verifies against that CA for host. It is the regional agent's first-contact check.
func VerifyPinned(pin, host string, now func() time.Time) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return errors.New("the console presented no certificate")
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
			return errors.New("the console's CA does not match the pin in the federation token: is this the right console?")
		}
		if _, err := certs[0].Verify(x509.VerifyOptions{DNSName: host, Roots: pool, CurrentTime: now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
			return fmt.Errorf("the console's certificate does not verify (check this host's clock): %w", err)
		}
		return nil
	}
}
