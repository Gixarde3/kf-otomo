package router

import (
	"fmt"
	"io/fs"
	"path"
	"sort"

	"github.com/otomo-live/otomo/services/gatepolicy/modmanifest"
)

// RateLimitNames are the gateway's per-address buckets, by the names a module manifest's
// rate_limit uses. The gateway refuses to start when its limiters are not exactly these.
var RateLimitNames = []string{"general", "login", "match", "provider", "telemetry"}

// Module is a validated module manifest as the gateway serves it: its routes, and the
// rate-limit bucket each one declared (keyed by MuxPattern), which the caller checks
// against the buckets it assigns.
type Module struct {
	Manifest   *modmanifest.Manifest
	Routes     []Route
	RateLimits map[string]string
}

// LoadModules reads <name>/module.json for every folder of fsys, validates each manifest
// with this gateway's rules (routes under /api/player/<name>, buckets from rateLimits), and
// returns the modules sorted by name. Any problem in any manifest is an error: a gateway
// serves every module it was given or does not start.
func LoadModules(fsys fs.FS, rateLimits []string) ([]Module, error) {
	files, err := fs.Glob(fsys, "*/module.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var mods []Module
	for _, f := range files {
		data, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		m, err := modmanifest.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if err := m.Validate(modmanifest.Options{RateLimits: rateLimits}); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if dir := path.Dir(f); dir != m.Name {
			return nil, fmt.Errorf("%s: the manifest names module %q; its folder must have that name", f, m.Name)
		}
		mods = append(mods, ModuleFrom(m))
	}
	return mods, nil
}

// ModuleFrom turns a validated manifest's routes into this package's Routes.
func ModuleFrom(m *modmanifest.Manifest) Module {
	mod := Module{Manifest: m, RateLimits: map[string]string{}}
	for _, r := range m.Routes {
		route := Route{
			Method:   r.Method,
			Pattern:  r.Path,
			Upstream: r.Upstream,
			Group:    groupOf(r.Issuer),
			MaxBody:  r.MaxBody,
			Stream:   r.Stream,
			Upload:   r.Upload,
			Class:    r.Class,
		}
		mod.Routes = append(mod.Routes, route)
		mod.RateLimits[route.MuxPattern()] = r.RateLimit
	}
	return mod
}

// groupOf maps a manifest's issuer onto the authentication group. Validate has refused
// every other value, so the default is unreachable; it fails closed to staff anyway.
func groupOf(i modmanifest.Issuer) Group {
	switch i {
	case modmanifest.IssuerPublic:
		return GroupPublic
	case modmanifest.IssuerPlayer:
		return GroupPlayer
	}
	return GroupStaff
}

// WithModules returns base with each module's routes in place of the base rows under the
// module's prefix: they take the position of the first row they replace (or go at the end
// when they replace none), so a module that declares exactly what the compiled table
// holds leaves the table unchanged, order and all.
func WithModules(base []Route, mods []Module) ([]Route, error) {
	out := append([]Route(nil), base...)
	seen := map[string]bool{}
	for _, mod := range mods {
		if seen[mod.Manifest.Name] {
			return nil, fmt.Errorf("module %s is loaded twice", mod.Manifest.Name)
		}
		seen[mod.Manifest.Name] = true
		prefixes := modmanifest.DefaultPrefixes(mod.Manifest.Name)
		var kept []Route
		at := -1
		for _, r := range out {
			under := false
			for _, p := range prefixes {
				under = under || modmanifest.UnderPrefix(r.Pattern, p)
			}
			if under {
				if at < 0 {
					at = len(kept)
				}
				continue
			}
			kept = append(kept, r)
		}
		if at < 0 {
			at = len(kept)
		}
		out = append(kept[:at:at], append(append([]Route(nil), mod.Routes...), kept[at:]...)...)
	}
	return out, nil
}
