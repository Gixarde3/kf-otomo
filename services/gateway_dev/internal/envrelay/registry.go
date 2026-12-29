// Package envrelay lets one gateway_dev operate more than one environment.
//
// The admin UI is served by one gateway_dev (the "local" environment). A registry file
// names other environments, each a gateway_dev of its own reachable at a base URL (over
// an SSH forward in the first deployment). The relay forwards a staff request for a
// named environment to that remote gateway_dev with the caller's token untouched; the
// remote verifies it against its own admin-auth keys and applies its own role table.
// Nothing here widens what any token may do: it moves a request, it never authorises one.
//
// With no registry file the package is inert beyond answering "which environment am I":
// single environment mode is identical to a build without it.
package envrelay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Kinds an environment can be. They are the build profile names (deploy/profiles).
const (
	KindProduction = "production"
	KindStaging    = "staging"
	KindDev        = "dev"
	// KindUnknown is what a gateway with no GATEWAY_DEV_ENVIRONMENT reports. The admin UI
	// treats it as production for every safety decision.
	KindUnknown = "unknown"
)

// Defaults and bounds for the per-environment settings.
const (
	DefaultTimeout          = 30 * time.Second
	MinTimeout              = time.Second
	MaxTimeout              = 10 * time.Minute
	DefaultMaxResponseBytes = 16 << 20
	MaxMaxResponseBytes     = 256 << 20
)

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Self is what this gateway says about its own environment.
type Self struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Label string `json:"label"`
}

// Environment is one remote environment this gateway may relay to.
type Environment struct {
	Name     string
	Label    string
	Kind     string
	Upstream *url.URL
	// Timeout bounds a whole non-streaming exchange, and the wait for response headers on
	// a stream.
	Timeout time.Duration
	// MaxResponseBytes caps a non-streaming response body.
	MaxResponseBytes int64
}

// Registry is the validated content of the environments file plus the implicit local
// environment.
type Registry struct {
	Self    Self
	Remotes []*Environment
	byName  map[string]*Environment
}

// Lookup returns the remote environment with that name.
func (r *Registry) Lookup(name string) (*Environment, bool) {
	e, ok := r.byName[name]
	return e, ok
}

// DefaultLabel is the plain-language name of a kind, used when the file gives none.
func DefaultLabel(kind string) string {
	switch kind {
	case KindProduction:
		return "Live game"
	case KindStaging:
		return "Test copy of the game"
	case KindDev:
		return "Development sandbox"
	}
	return "This environment"
}

// SelfFor builds the identity of a gateway from its build profile's environment.
func SelfFor(kind string) Self {
	if kind == "" {
		return Self{Name: "local", Kind: KindUnknown, Label: DefaultLabel(KindUnknown)}
	}
	return Self{Name: kind, Kind: kind, Label: DefaultLabel(kind)}
}

// Single is the registry of single environment mode: no remotes.
func Single(localKind string) *Registry {
	return &Registry{Self: SelfFor(localKind), byName: map[string]*Environment{}}
}

// Options carries what validation needs to know about the running process.
type Options struct {
	// LocalKind is GATEWAY_DEV_ENVIRONMENT.
	LocalKind string
	// ListenAddr is this gateway's own listen address (GATEWAY_DEV_LISTEN_ADDR), used to
	// refuse an upstream that names this very process.
	ListenAddr string
}

// file is the on-disk shape. JSON is accepted as well, being a subset of YAML.
type file struct {
	Local        *fileLocal  `yaml:"local"`
	Environments []fileEntry `yaml:"environments"`
}

type fileLocal struct {
	Name  string `yaml:"name"`
	Label string `yaml:"label"`
}

type fileEntry struct {
	Name             string `yaml:"name"`
	Label            string `yaml:"label"`
	Kind             string `yaml:"kind"`
	Upstream         string `yaml:"upstream"`
	Timeout          string `yaml:"timeout"`
	MaxResponseBytes int64  `yaml:"max_response_bytes"`
	// AllowNonLoopback permits an upstream host that is not loopback or
	// host.docker.internal, and https. The relay forwards staff tokens, so a plain-http
	// upstream beyond the machine would put them on a network in clear.
	AllowNonLoopback bool `yaml:"allow_non_loopback"`
}

// Load reads and validates the registry file at path.
func Load(path string, opts Options) (*Registry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("environments file: %w", err)
	}
	reg, err := Parse(raw, opts)
	if err != nil {
		return nil, fmt.Errorf("environments file %s: %w", path, err)
	}
	return reg, nil
}

// Parse validates registry content. Every problem is reported at once, so an operator
// fixes the file in one pass rather than one start-up at a time.
func Parse(raw []byte, opts Options) (*Registry, error) {
	var f file
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("not valid YAML or JSON (or has a key this version does not know): %w", err)
	}

	var problems []string
	bad := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if opts.LocalKind == "" {
		bad("this gateway has no GATEWAY_DEV_ENVIRONMENT, so it does not know which environment it is")
	}
	self := SelfFor(opts.LocalKind)
	if f.Local != nil {
		if f.Local.Name != "" {
			if !nameRE.MatchString(f.Local.Name) {
				bad("local.name %q must be 1-32 characters: a lowercase letter, then lowercase letters, digits or '-'", f.Local.Name)
			}
			self.Name = f.Local.Name
		}
		if f.Local.Label != "" {
			self.Label = f.Local.Label
		}
	}
	if len(self.Label) > 80 {
		bad("local.label is longer than 80 characters")
	}

	reg := &Registry{Self: self, byName: map[string]*Environment{}}
	for i, e := range f.Environments {
		where := fmt.Sprintf("environments[%d]", i)
		if e.Name != "" {
			where = fmt.Sprintf("environment %q", e.Name)
		}
		env, errs := validateEntry(e, where, self, opts)
		for _, msg := range errs {
			bad("%s", msg)
		}
		if env == nil {
			continue
		}
		if _, dup := reg.byName[env.Name]; dup {
			bad("%s: the name is used twice", where)
			continue
		}
		reg.byName[env.Name] = env
		reg.Remotes = append(reg.Remotes, env)
	}

	if len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "; "))
	}
	return reg, nil
}

func validateEntry(e fileEntry, where string, self Self, opts Options) (*Environment, []string) {
	var errs []string
	bad := func(format string, args ...any) { errs = append(errs, where+": "+fmt.Sprintf(format, args...)) }

	if !nameRE.MatchString(e.Name) {
		bad("name %q must be 1-32 characters: a lowercase letter, then lowercase letters, digits or '-'", e.Name)
	} else if e.Name == self.Name {
		bad("name is this gateway's own environment; the local environment is implicit and needs no entry")
	}
	switch e.Kind {
	case KindProduction, KindStaging, KindDev:
	default:
		bad("kind %q must be production, staging or dev", e.Kind)
	}
	label := e.Label
	if label == "" {
		label = DefaultLabel(e.Kind)
	}
	if len(label) > 80 {
		bad("label is longer than 80 characters")
	}

	timeout := DefaultTimeout
	if e.Timeout != "" {
		d, err := time.ParseDuration(e.Timeout)
		switch {
		case err != nil:
			bad("timeout %q is not a duration such as 30s", e.Timeout)
		case d < MinTimeout || d > MaxTimeout:
			bad("timeout %s must be between %s and %s", d, MinTimeout, MaxTimeout)
		default:
			timeout = d
		}
	}
	maxResp := int64(DefaultMaxResponseBytes)
	if e.MaxResponseBytes != 0 {
		if e.MaxResponseBytes < 1<<10 || e.MaxResponseBytes > MaxMaxResponseBytes {
			bad("max_response_bytes must be between 1024 and %d", int64(MaxMaxResponseBytes))
		} else {
			maxResp = e.MaxResponseBytes
		}
	}

	u, msg := parseUpstream(e.Upstream, e.AllowNonLoopback, opts.ListenAddr)
	if msg != "" {
		bad("upstream: %s", msg)
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return &Environment{
		Name: e.Name, Label: label, Kind: e.Kind, Upstream: u,
		Timeout: timeout, MaxResponseBytes: maxResp,
	}, nil
}

// parseUpstream accepts only a bare origin: the relay builds every path itself, so an
// upstream that carries a path, query or credentials is a mistake, not a feature.
func parseUpstream(raw string, allowNonLoopback bool, listenAddr string) (*url.URL, string) {
	if raw == "" {
		return nil, "is required (the remote gateway_dev's base URL, for example http://127.0.0.1:18091)"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Sprintf("%q is not an absolute URL", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Sprintf("scheme %q must be http or https", u.Scheme)
	}
	if u.User != nil {
		return nil, "must not carry a user name or password"
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, "must be a base URL only, with no path, query or fragment"
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	if !allowNonLoopback {
		if u.Scheme != "http" {
			return nil, "https needs allow_non_loopback: true (the default accepts plain http to this machine only)"
		}
		if !isLocalHost(host) {
			return nil, fmt.Sprintf("host %q is not loopback or host.docker.internal; set allow_non_loopback: true only if the link to it is private", host)
		}
	}
	if pointsAtSelf(host, port, listenAddr) {
		return nil, "points at this gateway itself; that would relay a request back into the same process"
	}
	u.Path = ""
	return u, ""
}

func isLocalHost(host string) bool {
	if host == "localhost" || host == "host.docker.internal" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

// pointsAtSelf is the static half of the loop guard: an upstream on a loopback address
// at this process's own listen port. (The dynamic half is the Via header, for anything
// this cannot see, such as a name that resolves back here.)
func pointsAtSelf(host, port, listenAddr string) bool {
	if listenAddr == "" {
		return false
	}
	_, lport, err := net.SplitHostPort(listenAddr)
	if err != nil || lport != port {
		return false
	}
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}
