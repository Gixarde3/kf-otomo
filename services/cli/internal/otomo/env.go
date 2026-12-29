package otomo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Environment is one otomo admin plane the CLI can talk to. BaseURL is where the admin
// UI and gateway_dev answer (for example https://admin.staging.example.com); a relay
// that fronts several environments behind one admin UI sets RelayPrefix
// ("/env/staging"), which is put between the base URL and every API path.
type Environment struct {
	Name        string `json:"name"`
	BaseURL     string `json:"base_url"`
	Kind        string `json:"kind"` // dev | staging | production
	RelayPrefix string `json:"relay_prefix,omitempty"`
	// Source says where the definition came from: "file" or "OTOMO_URL".
	Source string `json:"source,omitempty"`
	// Explicit is true when the environment was named with --env on this invocation (or
	// the MCP server's --env), not taken from OTOMO_ENV or a default. Production writes
	// require it.
	Explicit bool `json:"explicit"`
}

// IsProduction reports whether writes here need the production safeguards.
func (e Environment) IsProduction() bool { return e.Kind == "production" }

// URL joins the base URL, the relay prefix and an API path.
func (e Environment) URL(path string) string {
	return strings.TrimRight(e.BaseURL, "/") + strings.TrimRight(e.RelayPrefix, "/") + path
}

// RefreshCookieName is the name admin-auth's refresh cookie has on this environment's
// address. gateway_dev's environment relay (services/gateway_dev/internal/envrelay)
// renames a remote admin-auth's `__Host-otomo_refresh` to `__Host-otomo_refresh_<env>`
// on the way out and only accepts that name on the way in, where <env> is the registry
// name in the `/env/<env>` path. So a relay prefix of exactly `/env/<env>` uses the
// renamed cookie; any other prefix (or none) uses admin-auth's own name.
func (e Environment) RefreshCookieName() string {
	if seg, ok := strings.CutPrefix(strings.TrimRight(e.RelayPrefix, "/"), "/env/"); ok && seg != "" && !strings.Contains(seg, "/") {
		return refreshCookieName + "_" + seg
	}
	return refreshCookieName
}

// EnvFile is environments.json.
type EnvFile struct {
	Environments []Environment `json:"environments"`
	// Default is used when neither --env nor OTOMO_ENV names one. It may not name a
	// production environment: production is always chosen explicitly.
	Default string `json:"default,omitempty"`
}

var envName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ConfigDir is the per-user directory holding environments.json and credentials.json:
// %AppData%\otomo on Windows, ~/.config/otomo (or $XDG_CONFIG_HOME/otomo) on Linux,
// ~/Library/Application Support/otomo on macOS. OTOMO_CONFIG_DIR overrides it.
func ConfigDir() (string, error) {
	if d := os.Getenv("OTOMO_CONFIG_DIR"); d != "" {
		return d, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("cannot find the user config directory: %w", err)
	}
	return filepath.Join(base, "otomo"), nil
}

// LoadEnvFile reads environments.json; a missing file is an empty list.
func LoadEnvFile() (EnvFile, string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return EnvFile{}, "", err
	}
	path := filepath.Join(dir, "environments.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return EnvFile{}, path, nil
	}
	if err != nil {
		return EnvFile{}, path, err
	}
	var f EnvFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return EnvFile{}, path, fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	for i := range f.Environments {
		f.Environments[i].Source = "file"
		if err := ValidateEnvironment(f.Environments[i]); err != nil {
			return EnvFile{}, path, fmt.Errorf("%s: %w", path, err)
		}
	}
	return f, path, nil
}

// SaveEnvFile writes environments.json atomically.
func SaveEnvFile(f EnvFile) (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	for i := range f.Environments {
		f.Environments[i].Source = ""
		f.Environments[i].Explicit = false
	}
	sort.Slice(f.Environments, func(i, j int) bool { return f.Environments[i].Name < f.Environments[j].Name })
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "environments.json")
	return path, writePrivateFile(path, append(raw, '\n'), false)
}

// ValidateEnvironment checks one definition.
func ValidateEnvironment(e Environment) error {
	if !envName.MatchString(e.Name) {
		return fmt.Errorf("environment name %q must be lower-case letters, digits, - or _ (max 32)", e.Name)
	}
	switch e.Kind {
	case "dev", "staging", "production":
	default:
		return fmt.Errorf("environment %s: kind must be dev, staging or production, not %q", e.Name, e.Kind)
	}
	u, err := url.Parse(e.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("environment %s: base_url must be an absolute http(s) URL", e.Name)
	}
	if u.Scheme == "http" && e.Kind == "production" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("environment %s: a production base_url must use https", e.Name)
	}
	if e.RelayPrefix != "" && (!strings.HasPrefix(e.RelayPrefix, "/") || strings.ContainsAny(e.RelayPrefix, "?#")) {
		return fmt.Errorf("environment %s: relay_prefix must be a path starting with /", e.Name)
	}
	return nil
}

func isLoopbackHost(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// ResolveEnv picks the one environment an invocation talks to. flagName is --env (the
// only explicit choice); then OTOMO_ENV; then the file's default. OTOMO_URL defines an
// ad-hoc environment (kind from OTOMO_ENV_KIND, production when unset, so it is safe by
// default) named OTOMO_ENV or "env" when the file has no such name.
func ResolveEnv(flagName string) (Environment, *Error) {
	f, path, err := LoadEnvFile()
	if err != nil {
		return Environment{}, Fail("usage", "%v", err)
	}
	name, explicit := flagName, flagName != ""
	if name == "" {
		name = os.Getenv("OTOMO_ENV")
	}
	if u := os.Getenv("OTOMO_URL"); u != "" {
		adhoc := name
		if adhoc == "" {
			adhoc = "env"
		}
		if _, inFile := findEnv(f, adhoc); !inFile {
			kind := os.Getenv("OTOMO_ENV_KIND")
			if kind == "" {
				kind = "production"
			}
			e := Environment{Name: adhoc, BaseURL: u, Kind: kind, RelayPrefix: os.Getenv("OTOMO_RELAY_PREFIX"), Source: "OTOMO_URL", Explicit: explicit}
			if err := ValidateEnvironment(e); err != nil {
				return Environment{}, Fail("usage", "OTOMO_URL: %v", err)
			}
			return e, nil
		}
	}
	if name == "" {
		name = f.Default
		if name == "" {
			if len(f.Environments) == 1 && f.Environments[0].Kind != "production" {
				name = f.Environments[0].Name
			} else {
				return Environment{}, Fail("no_environment", "no environment selected (%d defined in %s)", len(f.Environments), path)
			}
		}
	}
	e, ok := findEnv(f, name)
	if !ok {
		return Environment{}, Fail("unknown_environment", "no environment named %q in %s", name, path)
	}
	if !explicit && os.Getenv("OTOMO_ENV") == "" && e.IsProduction() {
		return Environment{}, Fail("refused_by_policy", "the default environment %q is production; production is never a default", name).
			WithHint("Pass --env " + name + " explicitly.")
	}
	e.Explicit = explicit
	return e, nil
}

func findEnv(f EnvFile, name string) (Environment, bool) {
	for _, e := range f.Environments {
		if e.Name == name {
			return e, true
		}
	}
	return Environment{}, false
}
