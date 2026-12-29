// Package hop encrypts and authenticates every HTTP call that leaves one host of a stack for another
// (design/48-console-federation-and-multi-host.md §9).
//
// A stack split over hosts (deploy/multihost) runs one hop per host. Services keep calling each other
// by their compose names (http://session:8080) exactly as on one host: on a host where a service does
// not run, the hop container carries that service's name as a network alias, so the call reaches the
// hop, which carries it to the host where the service runs. No service is changed and none learns it
// has been split.
//
//	caller ──plain HTTP, this host's bridge only──▶ hop (forward) ══TLS 1.3, mutual, over WireGuard══▶ hop (serve) ──▶ service
//
// Each side refuses what is not meant for it:
//
//   - The serve listener speaks TLS only and requires a client certificate from the hop CA (a CA of
//     its own, never the fleet CA) whose URI SAN names a configured peer, connecting from an address
//     in that peer's allow-list. A plain-HTTP request, a certificate from any other CA, a valid
//     certificate of a host that is not a peer, or a peer's certificate from an address not on its
//     list is refused before any request is read. Then a route must be one this host serves to that
//     peer.
//   - A forward listener accepts a request only from its allow-listed source networks (this host's
//     compose bridges), and only for a name it forwards.
//   - The services themselves publish no port on any host interface in the multi-host compose files,
//     so the hop's serve listener is the only way into a host from another.
//
// The hop is a transparent HTTP proxy: it does not add, drop or rewrite X-Forwarded-For or any other
// header, so a service that trusts its caller's forwarding headers (Auth, behind the player gateway)
// sees what it would see on one host. That is safe only because both ends authenticate each other and
// each route names the source networks allowed to use it.
package hop

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
)

// RouteHeader names the route a forwarded request is for: "<service name>:<port>".
const RouteHeader = "X-Otomo-Hop-Route"

// Config is the hop's configuration file (JSON).
type Config struct {
	// Host is this host's name, the one its hop certificate carries (pki.HopURI).
	Host string `json:"host"`
	// Listen is the serve listener, normally this host's WireGuard address and port 7400. Empty: this
	// host serves nothing to others.
	Listen string `json:"listen"`
	// HealthListen serves /healthz and /readyz. Default ":9400".
	HealthListen string `json:"health_listen"`
	TLS          struct {
		CertFile string `json:"cert_file"`
		KeyFile  string `json:"key_file"`
		CAFile   string `json:"ca_file"`
	} `json:"tls"`
	Peers   []Peer    `json:"peers"`
	Serve   []Serve   `json:"serve"`
	Forward []Forward `json:"forward"`
}

// Peer is another host of the stack.
type Peer struct {
	Name string `json:"name"`
	// Addr is the peer's serve listener, host:port.
	Addr string `json:"addr"`
	// AllowFrom is where the peer's calls come from: its WireGuard address, as CIDRs.
	AllowFrom []string `json:"allow_from"`
}

// Serve is one route this host serves to peers.
type Serve struct {
	// Route is "<service name>:<port>", as the caller addressed it.
	Route string `json:"route"`
	// To is the local target; default "http://<route>".
	To string `json:"to"`
	// Peers may use it; at least one.
	Peers []string `json:"peers"`
}

// Forward is one local listener whose names are carried to a peer.
type Forward struct {
	// Listen is the local listen address, ":<port>". The port is the port of every route it carries.
	Listen string `json:"listen"`
	// Names are the service names (network aliases of the hop container) carried on this port.
	Names []string `json:"names"`
	Peer  string   `json:"peer"`
	// From are the source networks that may use these names: this host's compose bridges, normally
	// otomo-net; the otomo-gateway network for the player gateway's route to Auth.
	From []string `json:"from"`
}

// LoadConfig reads and validates a configuration file.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(raw)
}

// ParseConfig validates configuration content, reporting every problem at once.
func ParseConfig(raw []byte) (*Config, error) {
	var c Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("not the expected JSON (or has a key this version does not know): %w", err)
	}
	if c.HealthListen == "" {
		c.HealthListen = ":9400"
	}
	var problems []string
	bad := func(f string, a ...any) { problems = append(problems, fmt.Sprintf(f, a...)) }
	if !pki.ValidID(c.Host) {
		bad("host %q must be 1-32 lowercase letters, digits and dashes", c.Host)
	}
	if c.TLS.CertFile == "" || c.TLS.KeyFile == "" || c.TLS.CAFile == "" {
		bad("tls.cert_file, tls.key_file and tls.ca_file are required")
	}
	peers := map[string]bool{}
	for i, p := range c.Peers {
		switch {
		case !pki.ValidID(p.Name) || p.Name == c.Host:
			bad("peers[%d]: name %q must be a host id other than this host's", i, p.Name)
		case peers[p.Name]:
			bad("peers[%d]: %q is listed twice", i, p.Name)
		}
		peers[p.Name] = true
		if _, _, err := net.SplitHostPort(p.Addr); err != nil {
			bad("peers[%d]: addr %q is not host:port", i, p.Addr)
		}
		if len(p.AllowFrom) == 0 {
			bad("peers[%d]: allow_from is required (the peer's WireGuard address)", i)
		}
		for _, cidr := range p.AllowFrom {
			if _, err := netip.ParsePrefix(cidr); err != nil {
				bad("peers[%d]: allow_from %q is not a CIDR", i, cidr)
			}
		}
	}
	if len(c.Serve) > 0 && c.Listen == "" {
		bad("serve routes need listen (this host's WireGuard address and port)")
	}
	if c.Listen != "" {
		if host, _, err := net.SplitHostPort(c.Listen); err != nil {
			bad("listen %q is not host:port", c.Listen)
		} else if ip, err := netip.ParseAddr(host); err != nil || ip.IsUnspecified() {
			// The serve listener binds one address, the WireGuard one, never every interface: the
			// binding is half of the rule that nothing reaches this host's services from outside
			// the WireGuard network.
			bad("listen %q must name one IP address (this host's WireGuard address), not a wildcard or a name", c.Listen)
		}
	}
	served := map[string]bool{}
	for i, s := range c.Serve {
		if err := checkRoute(s.Route); err != nil {
			bad("serve[%d]: %v", i, err)
		}
		if served[s.Route] {
			bad("serve[%d]: route %q is listed twice", i, s.Route)
		}
		served[s.Route] = true
		if s.To != "" {
			if u, err := url.Parse(s.To); err != nil || u.Scheme != "http" || u.Host == "" || (u.Path != "" && u.Path != "/") {
				bad("serve[%d]: to %q must be http://host:port", i, s.To)
			}
		}
		if len(s.Peers) == 0 {
			bad("serve[%d]: peers is required", i)
		}
		for _, p := range s.Peers {
			if !peers[p] {
				bad("serve[%d]: peer %q is not in peers", i, p)
			}
		}
	}
	names := map[string]bool{}
	for i, f := range c.Forward {
		port, err := listenPort(f.Listen)
		if err != nil {
			bad("forward[%d]: %v", i, err)
		}
		if !peers[f.Peer] {
			bad("forward[%d]: peer %q is not in peers", i, f.Peer)
		}
		if len(f.From) == 0 {
			bad("forward[%d]: from is required (the local networks that may use these names)", i)
		}
		for _, cidr := range f.From {
			if _, err := netip.ParsePrefix(cidr); err != nil {
				bad("forward[%d]: from %q is not a CIDR", i, cidr)
			}
		}
		if len(f.Names) == 0 {
			bad("forward[%d]: names is required", i)
		}
		for _, n := range f.Names {
			r := n + ":" + port
			if err := checkRoute(r); err != nil {
				bad("forward[%d]: %v", i, err)
			}
			if names[r] {
				bad("forward[%d]: %s is forwarded twice", i, r)
			}
			names[r] = true
		}
	}
	if len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "; "))
	}
	return &c, nil
}

func checkRoute(r string) error {
	name, port, err := net.SplitHostPort(r)
	if err != nil || name == "" {
		return fmt.Errorf("route %q is not <service name>:<port>", r)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("route %q has a bad port", r)
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return fmt.Errorf("route %q: a service name is lowercase letters, digits, '-', '_' and '.'", r)
		}
	}
	return nil
}

func listenPort(addr string) (string, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return "", fmt.Errorf("listen %q is not [host]:port", addr)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("listen %q has a bad port", addr)
	}
	return port, nil
}

// Credentials are the loaded certificate, key and CA.
type Credentials struct {
	Cert tls.Certificate
	Pool *x509.CertPool
}

// LoadCredentials reads this host's hop key pair and the hop CA, and checks the certificate names
// host.
func LoadCredentials(c *Config) (*Credentials, error) {
	pair, err := tls.LoadX509KeyPair(c.TLS.CertFile, c.TLS.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("the hop key pair: %w", err)
	}
	if err := checkKeyFile(c.TLS.KeyFile); err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	if h, err := pki.HopOf(leaf); err != nil || h != c.Host {
		return nil, fmt.Errorf("the hop certificate %s does not name host %q", c.TLS.CertFile, c.Host)
	}
	raw, err := os.ReadFile(c.TLS.CAFile)
	if err != nil {
		return nil, fmt.Errorf("the hop CA: %w", err)
	}
	cas, err := pki.ParseCertificates(raw)
	if err != nil {
		return nil, fmt.Errorf("the hop CA %s: %w", c.TLS.CAFile, err)
	}
	pool := x509.NewCertPool()
	for _, ca := range cas {
		pool.AddCert(ca)
	}
	pair.Leaf = leaf
	return &Credentials{Cert: pair, Pool: pool}, nil
}

func checkKeyFile(path string) error {
	if os.PathSeparator == '\\' {
		return nil // no permission bits to check on Windows
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("the hop key %s is readable by group or other (mode %o); chmod 600 it", path, st.Mode().Perm())
	}
	return nil
}

// prefixes parses CIDRs that ParseConfig has already checked.
func prefixes(cidrs []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

func allowed(list []netip.Prefix, remote string) bool {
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

// Routes lists every route of the configuration, served and forwarded, for logs and checks.
func (c *Config) Routes() (served, forwarded []string) {
	for _, s := range c.Serve {
		served = append(served, s.Route)
	}
	for _, f := range c.Forward {
		port, _ := listenPort(f.Listen)
		for _, n := range f.Names {
			forwarded = append(forwarded, n+":"+port)
		}
	}
	sort.Strings(served)
	sort.Strings(forwarded)
	return served, forwarded
}
