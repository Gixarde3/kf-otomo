// Package modmanifest is the module manifest: what an optional piece of otomo (a module)
// declares about itself, so that otomo can serve it without its own code changing. A
// manifest is a JSON document (module.schema.json in this folder is its JSON Schema); Parse
// reads one strictly and Validate refuses what otomo must never load.
//
// It lives in gatepolicy because a manifest's routes are classed in the gates' closed
// vocabulary, and because every service that will read a manifest (the gateway for its
// routes, the CLI for MCP tools, Config for schemas) already imports this module.
//
// The package is pure: no file is read except through the fs.FS a caller passes.
package modmanifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/otomo-live/otomo/services/gatepolicy"
)

// FormatVersion is the manifest_version this package reads.
const FormatVersion = 1

// Manifest is one module's manifest.
type Manifest struct {
	// Schema is the optional "$schema" an editor uses; it is not read.
	Schema          string         `json:"$schema,omitempty"`
	ManifestVersion int            `json:"manifest_version"`
	Name            string         `json:"name"`
	Version         string         `json:"version"`
	Description     string         `json:"description,omitempty"`
	Otomo           string         `json:"otomo"`
	Depends         []Dependency   `json:"depends,omitempty"`
	Routes          []Route        `json:"routes,omitempty"`
	Secrets         []Secret       `json:"secrets,omitempty"`
	Migrations      *Migrations    `json:"migrations,omitempty"`
	AdminPanels     []AdminPanel   `json:"admin_panels,omitempty"`
	MCPTools        []MCPTool      `json:"mcp_tools,omitempty"`
	ConfigSchemas   []ConfigSchema `json:"config_schemas,omitempty"`
}

// Dependency is another module this one needs, with the versions of it that will do.
type Dependency struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Issuer is the one token issuer a route accepts: the gateway's authentication group.
// "public" means the gateway checks no token (the upstream may verify one itself).
type Issuer string

// The issuers a route may name.
const (
	IssuerPublic Issuer = "public"
	IssuerPlayer Issuer = "player"
	IssuerStaff  Issuer = "staff"
)

// errIssuerCount is what a route that lists other than one issuer gets.
var errIssuerCount = errors.New("a route accepts exactly one token issuer")

// UnmarshalJSON takes a string, and refuses a list with a message about the rule rather
// than about the type: a route that accepts two issuers is the mistake the rule exists for.
func (i *Issuer) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*i = Issuer(s)
		return nil
	}
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		return fmt.Errorf("issuer must be a string")
	}
	if len(list) != 1 {
		return fmt.Errorf("%w; this one lists %d", errIssuerCount, len(list))
	}
	return fmt.Errorf("issuer must be a string, not a list: write %q", list[0])
}

// Route is one route the gateway serves for the module.
type Route struct {
	Method   string `json:"method"`
	Path     string `json:"path"`
	Upstream string `json:"upstream"`
	// Class is the route's class in the gates' registry (gatepolicy.Classes).
	Class  string `json:"class"`
	Issuer Issuer `json:"issuer"`
	// RateLimit names the gateway's per-address bucket; empty is the general one.
	RateLimit string `json:"rate_limit,omitempty"`
	// MaxBody caps the request body in bytes; 0 is the gateway's default.
	MaxBody int64 `json:"max_body,omitempty"`
	Stream  bool  `json:"stream,omitempty"`
	Upload  bool  `json:"upload,omitempty"`
}

// Secret names a secret the module needs. A manifest never holds a value: the operator
// provides it the way every other otomo secret is provided.
type Secret struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// MigrationsCompatExpandOnly is the one compat rule a module's migrations may follow.
const MigrationsCompatExpandOnly = "expand-only"

// Migrations is where the module's database migrations are, relative to the manifest.
type Migrations struct {
	Dir    string `json:"dir"`
	Compat string `json:"compat"`
}

// AdminPanel is a page the module adds to the admin website.
type AdminPanel struct {
	Route   string `json:"route"`
	Title   string `json:"title"`
	Bundle  string `json:"bundle"`
	MinRole string `json:"min_role"`
}

// MCPTool is a tool the module adds to the otomo MCP server, with its class
// (services/cli/internal/mcp/scope.go), which is what a service account's scope reasons about.
type MCPTool struct {
	Name        string `json:"name"`
	Class       string `json:"class"`
	Description string `json:"description,omitempty"`
}

// ConfigSchema is a config namespace the module publishes documents in.
type ConfigSchema struct {
	Namespace string `json:"namespace"`
	Audience  string `json:"audience"`
	Schema    string `json:"schema"`
}

// The closed vocabularies a manifest may use.
var (
	Methods      = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "*"}
	Issuers      = []Issuer{IssuerPublic, IssuerPlayer, IssuerStaff}
	StaffRoles   = []string{"viewer", "live_ops", "admin"}
	ToolClasses  = []string{"read", "prepare", "propose", "publish", "never"}
	Audiences    = []string{"client", "server"}
	nameRE       = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	upstreamRE   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	rateLimitRE  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	secretRE     = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	toolNameRE   = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	namespaceRE  = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)
	keyRE        = regexp.MustCompile(`^\$?[a-z][a-z0-9_]*$`)
	pathSafeRE   = regexp.MustCompile(`^[A-Za-z0-9_.{}/-]+$`)
	panelRouteRE = regexp.MustCompile(`^/[a-z0-9_/-]+$`)
)

// Parse reads a manifest strictly: an unknown field, a key spelled in another case, a key
// given twice, or anything after the document is an error. encoding/json alone would take
// the last of two keys and match keys case-insensitively, so "issuer" given twice would
// silently be one issuer.
func Parse(data []byte) (*Manifest, error) {
	if err := checkKeys(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("manifest: data after the document")
	}
	return &m, nil
}

// checkKeys walks the document and refuses a key that is not lower snake case (every key
// of the format is) or appears twice in one object.
func checkKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var stack []*keyFrame
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("manifest: %w", err)
		}
		var top *keyFrame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if top != nil && top.object && top.wantKey {
			if tok == json.Delim('}') {
				stack = stack[:len(stack)-1]
				valueEnded(stack)
				continue
			}
			k, _ := tok.(string)
			where := top.where
			if where == "" {
				where = "the document"
			}
			if !keyRE.MatchString(k) {
				return fmt.Errorf("manifest: %s: unknown field %q", where, k)
			}
			if top.keys[k] {
				return fmt.Errorf("manifest: %s: field %q given twice", where, k)
			}
			top.keys[k] = true
			top.cur = k
			top.wantKey = false
			continue
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			where := ""
			if top != nil && top.object {
				where = strings.TrimPrefix(top.where+"."+top.cur, ".")
			} else if top != nil {
				where = top.where + "[]"
			}
			stack = append(stack, &keyFrame{object: tok == json.Delim('{'), where: where, keys: map[string]bool{}, wantKey: true})
		case json.Delim(']'):
			stack = stack[:len(stack)-1]
			valueEnded(stack)
		default:
			valueEnded(stack)
		}
	}
}

// keyFrame is one open object or array while checkKeys walks a document.
type keyFrame struct {
	object  bool
	where   string          // the JSON path of this object or array, "" for the document
	keys    map[string]bool // the keys seen so far, for an object
	cur     string          // the key whose value is being read, for an object
	wantKey bool            // the next token is a key, for an object
}

// valueEnded tells the enclosing object, if any, that a key or its end comes next.
func valueEnded(stack []*keyFrame) {
	if len(stack) > 0 && stack[len(stack)-1].object {
		stack[len(stack)-1].wantKey = true
	}
}

// Options are what the loading service knows that a manifest cannot say about itself.
type Options struct {
	// Prefixes returns the path prefixes a module's routes must be under. Nil means
	// DefaultPrefixes.
	Prefixes func(name string) []string
	// RateLimits lists the bucket names the loading service has. Nil accepts any
	// well-formed name.
	RateLimits []string
}

// DefaultPrefixes is where a module's routes live unless the loader says otherwise: its own
// subtree of the player API, /api/player/<name>.
func DefaultPrefixes(name string) []string { return []string{"/api/player/" + name} }

// UnderPrefix reports whether path is prefix itself or in its subtree.
func UnderPrefix(p, prefix string) bool {
	prefix = strings.TrimSuffix(prefix, "/")
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}

// prefixes returns the prefixes the module's routes must be under.
func (o Options) prefixes(name string) []string {
	if o.Prefixes != nil {
		return o.Prefixes(name)
	}
	return DefaultPrefixes(name)
}

// Errors is every problem Validate found, in document order.
type Errors []string

func (e Errors) Error() string { return "manifest: " + strings.Join(e, "; ") }

// Validate checks a parsed manifest. It returns nil or an Errors listing every problem,
// each prefixed with where it is (routes[2], mcp_tools[0], ...).
func (m *Manifest) Validate(o Options) error {
	var errs Errors
	add := func(where, format string, args ...any) {
		errs = append(errs, where+": "+fmt.Sprintf(format, args...))
	}

	if m.ManifestVersion != FormatVersion {
		add("manifest_version", "is %d; this otomo reads %d", m.ManifestVersion, FormatVersion)
	}
	if !nameRE.MatchString(m.Name) {
		add("name", "%q must be lower case letters, digits and _, starting with a letter, at most 32", m.Name)
	}
	if _, err := ParseVersion(m.Version); err != nil {
		add("version", "%v", err)
	}
	if _, err := ParseRange(m.Otomo); err != nil {
		add("otomo", "%v", err)
	}

	seenDep := map[string]bool{}
	for i, d := range m.Depends {
		where := fmt.Sprintf("depends[%d]", i)
		switch {
		case !nameRE.MatchString(d.Name):
			add(where, "name %q is not a module name", d.Name)
		case d.Name == m.Name:
			add(where, "a module cannot depend on itself")
		case seenDep[d.Name]:
			add(where, "%s is listed twice", d.Name)
		}
		seenDep[d.Name] = true
		if _, err := ParseRange(d.Version); err != nil {
			add(where, "%v", err)
		}
	}

	m.validateRoutes(o, add)

	seenSecret := map[string]bool{}
	for i, s := range m.Secrets {
		where := fmt.Sprintf("secrets[%d]", i)
		if !secretRE.MatchString(s.Name) {
			add(where, "name %q must be an environment-variable name (A-Z, 0-9, _)", s.Name)
		}
		if seenSecret[s.Name] {
			add(where, "%s is listed twice", s.Name)
		}
		seenSecret[s.Name] = true
	}

	if mg := m.Migrations; mg != nil {
		if err := checkRelPath(mg.Dir, ""); err != nil {
			add("migrations.dir", "%v", err)
		}
		if mg.Compat != MigrationsCompatExpandOnly {
			add("migrations.compat", "is %q; a module's migrations must be %q (every file -- otomo:compat backward)", mg.Compat, MigrationsCompatExpandOnly)
		}
	}

	seenPanel := map[string]bool{}
	for i, p := range m.AdminPanels {
		where := fmt.Sprintf("admin_panels[%d]", i)
		if !panelRouteRE.MatchString(p.Route) || !UnderPrefix(p.Route, "/modules/"+m.Name) {
			add(where, "route %q must be /modules/%s or under it", p.Route, m.Name)
		}
		if seenPanel[p.Route] {
			add(where, "route %q is listed twice", p.Route)
		}
		seenPanel[p.Route] = true
		if strings.TrimSpace(p.Title) == "" || len(p.Title) > 64 {
			add(where, "title must be 1 to 64 characters")
		}
		if err := checkRelPath(p.Bundle, ".js"); err != nil {
			add(where, "bundle: %v", err)
		}
		if !slices.Contains(StaffRoles, p.MinRole) {
			add(where, "min_role %q is not one of %s", p.MinRole, strings.Join(StaffRoles, ", "))
		}
	}

	seenTool := map[string]bool{}
	for i, t := range m.MCPTools {
		where := fmt.Sprintf("mcp_tools[%d]", i)
		if !toolNameRE.MatchString(t.Name) || !strings.HasPrefix(t.Name, m.Name+".") {
			add(where, "name %q must be %s.<tool>, lower case and dot-separated", t.Name, m.Name)
		}
		if seenTool[t.Name] {
			add(where, "%s is listed twice", t.Name)
		}
		seenTool[t.Name] = true
		switch {
		case t.Class == "":
			add(where, "has no class; every tool is one of %s", strings.Join(ToolClasses, ", "))
		case !slices.Contains(ToolClasses, t.Class):
			add(where, "class %q is not one of %s", t.Class, strings.Join(ToolClasses, ", "))
		}
	}

	seenNS := map[string]bool{}
	for i, c := range m.ConfigSchemas {
		where := fmt.Sprintf("config_schemas[%d]", i)
		if !namespaceRE.MatchString(c.Namespace) || !(c.Namespace == m.Name || strings.HasPrefix(c.Namespace, m.Name+".")) {
			add(where, "namespace %q must be %s or %s.<name>", c.Namespace, m.Name, m.Name)
		}
		if seenNS[c.Namespace] {
			add(where, "namespace %q is listed twice", c.Namespace)
		}
		seenNS[c.Namespace] = true
		if !slices.Contains(Audiences, c.Audience) {
			add(where, "audience %q is not one of %s", c.Audience, strings.Join(Audiences, ", "))
		}
		if err := checkRelPath(c.Schema, ".json"); err != nil {
			add(where, "schema: %v", err)
		}
	}

	if len(errs) > 0 {
		return errs
	}
	return nil
}

func (m *Manifest) validateRoutes(o Options, add func(where, format string, args ...any)) {
	prefixes := o.prefixes(m.Name)
	seen := map[string]bool{}
	mux := http.NewServeMux()
	for i, r := range m.Routes {
		where := fmt.Sprintf("routes[%d]", i)
		if !slices.Contains(Methods, r.Method) {
			add(where, "method %q is not one of %s", r.Method, strings.Join(Methods, " "))
		}
		pathOK := strings.HasPrefix(r.Path, "/") && pathSafeRE.MatchString(r.Path) &&
			path.Clean(r.Path) == strings.TrimSuffix(r.Path, "/") || r.Path == "/"
		if !pathOK {
			add(where, "path %q must be an absolute, clean path", r.Path)
		}
		under := false
		for _, p := range prefixes {
			under = under || UnderPrefix(r.Path, p)
		}
		if !under {
			add(where, "path %q is outside this module's prefix (%s)", r.Path, strings.Join(prefixes, ", "))
		}
		key := r.Method + " " + r.Path
		if seen[key] {
			add(where, "%s is declared twice", key)
		}
		seen[key] = true
		if pathOK && under && !seen[key+"#mux"] {
			seen[key+"#mux"] = true
			if err := tryHandle(mux, r.Method, r.Path); err != nil {
				add(where, "%v", err)
			}
		}
		if !upstreamRE.MatchString(r.Upstream) {
			add(where, "upstream %q is not a service name", r.Upstream)
		}
		switch {
		case r.Issuer == "":
			add(where, "names no token issuer; %v (public, player or staff)", errIssuerCount)
		case !slices.Contains(Issuers, r.Issuer):
			add(where, "issuer %q is not one of public, player, staff", r.Issuer)
		}
		if err := gatepolicy.CheckRoute(key, gatepolicy.Class(r.Class)); err != nil {
			add(where, "%v", err)
		}
		if r.RateLimit != "" {
			if !rateLimitRE.MatchString(r.RateLimit) {
				add(where, "rate_limit %q is not a bucket name", r.RateLimit)
			} else if o.RateLimits != nil && !slices.Contains(o.RateLimits, r.RateLimit) {
				add(where, "rate_limit %q is not a bucket this gateway has (%s)", r.RateLimit, strings.Join(o.RateLimits, ", "))
			}
		}
		if r.MaxBody < 0 {
			add(where, "max_body is negative")
		}
	}
}

// tryHandle registers the route's pattern on a scratch mux, which is how a pattern that
// net/http would refuse, or that conflicts with another of the module's, is found here
// rather than as a panic at start-up.
func tryHandle(mux *http.ServeMux, method, p string) (err error) {
	pattern := p
	if method != "*" {
		pattern = method + " " + p
	}
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("pattern %q: %v", pattern, v)
		}
	}()
	mux.Handle(pattern, http.NotFoundHandler())
	return nil
}

// checkRelPath refuses an empty, absolute or escaping path, and one without ext when ext
// is set. Paths in a manifest are relative to the manifest's own folder.
func checkRelPath(p, ext string) error {
	switch {
	case p == "":
		return errors.New("is empty")
	case strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, ":"):
		return fmt.Errorf("%q must be relative to the manifest, with / separators", p)
	case path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../"):
		return fmt.Errorf("%q must be a clean path inside the module", p)
	case ext != "" && !strings.HasSuffix(p, ext):
		return fmt.Errorf("%q must end in %s", p, ext)
	}
	return nil
}
