package otomo

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Credential is what `otomo login` stores for one environment. It is bound to the base
// URL it was obtained from, so editing an environment's URL never sends a token to a
// different host.
type Credential struct {
	BaseURL       string    `json:"base_url"`
	AccessToken   string    `json:"access_token"`
	RefreshCookie string    `json:"refresh_cookie,omitempty"`
	ExpiresAt     time.Time `json:"expires_at"`
	UserID        string    `json:"user_id"`
	UserName      string    `json:"user_name"`
	Roles         []string  `json:"roles"`
	SavedAt       time.Time `json:"saved_at"`
}

// CredFile is credentials.json.
type CredFile struct {
	Environments map[string]Credential `json:"environments"`
}

func credPath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "credentials.json"), nil
}

// LoadCreds reads credentials.json; a missing file is empty.
func LoadCreds() (CredFile, error) {
	path, err := credPath()
	if err != nil {
		return CredFile{}, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return CredFile{Environments: map[string]Credential{}}, nil
	}
	if err != nil {
		return CredFile{}, err
	}
	var f CredFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return CredFile{}, fmt.Errorf("%s is not valid JSON", path)
	}
	if f.Environments == nil {
		f.Environments = map[string]Credential{}
	}
	for _, c := range f.Environments {
		RegisterSecret(c.AccessToken)
		RegisterSecret(c.RefreshCookie)
	}
	return f, nil
}

// SaveCreds writes credentials.json with owner-only permissions.
func SaveCreds(f CredFile) error {
	path, err := credPath()
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(path, append(raw, '\n'), true)
}

// writePrivateFile writes atomically (temp file, then rename) with mode 0600 in a 0700
// directory. On Windows, POSIX modes do not apply; when secret is set the file's ACL is
// narrowed to the current user with icacls (see restrictACL), best effort.
func writePrivateFile(path string, data []byte, secret bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil && !isWindows() {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	if secret {
		restrictACL(path)
	}
	return nil
}

// TokenClaims is the part of a staff JWT the CLI reads without verifying it (the
// server verifies; the CLI only needs the expiry, role and agent label to explain
// itself and to fail fast on an expired token).
type TokenClaims struct {
	Subject   string   `json:"sub"`
	Name      string   `json:"name"`
	Roles     []string `json:"roles"`
	CLI       bool     `json:"cli"`
	Agent     string   `json:"agent"`
	SA        string   `json:"sa"`
	ID        string   `json:"jti"`
	ExpiresAt int64    `json:"exp"`
	IssuedAt  int64    `json:"iat"`
}

// Expiry returns exp as a time.
func (c TokenClaims) Expiry() time.Time { return time.Unix(c.ExpiresAt, 0) }

// PeekClaims decodes a JWT payload without verifying it.
func PeekClaims(tok string) (TokenClaims, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return TokenClaims{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return TokenClaims{}, false
	}
	var c TokenClaims
	if json.Unmarshal(raw, &c) != nil {
		return TokenClaims{}, false
	}
	return c, true
}

// TokenSource is the credential an invocation uses.
type TokenSource struct {
	Token  string
	From   string // "--token-file", "OTOMO_TOKEN_<ENV>", "OTOMO_TOKEN", "OTOMO_SERVICE_SECRET", "login"
	Stored *Credential
	// ServiceSecret is a service-account secret (otsa_...). Token is then empty until the
	// client exchanges the secret for a short-lived access token, and again whenever that
	// token is about to expire, so a long-running agent never holds a token past its life.
	ServiceSecret string
}

// ServiceSecretPrefix starts every service-account secret.
const ServiceSecretPrefix = "otsa_"

// envServiceSecretVar is OTOMO_SERVICE_SECRET_<NAME>.
func envServiceSecretVar(env string) string {
	return "OTOMO_SERVICE_SECRET_" + strings.ToUpper(strings.ReplaceAll(env, "-", "_"))
}

// envTokenVar is OTOMO_TOKEN_<NAME>, upper-cased with - turned into _.
func envTokenVar(env string) string {
	return "OTOMO_TOKEN_" + strings.ToUpper(strings.ReplaceAll(env, "-", "_"))
}

// FindToken picks the credential for env: --token-file, then OTOMO_TOKEN_<ENV>, then
// OTOMO_TOKEN, then a stored login bound to the same base URL.
func FindToken(env Environment, tokenFile string) (TokenSource, *Error) {
	if tokenFile != "" {
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			return TokenSource{}, Fail("auth_required", "cannot read --token-file: %v", err)
		}
		t := strings.TrimSpace(string(raw))
		RegisterSecret(t)
		return TokenSource{Token: t, From: "--token-file"}, nil
	}
	if t := strings.TrimSpace(os.Getenv(envTokenVar(env.Name))); t != "" {
		RegisterSecret(t)
		return TokenSource{Token: t, From: envTokenVar(env.Name)}, nil
	}
	if t := strings.TrimSpace(os.Getenv("OTOMO_TOKEN")); t != "" {
		RegisterSecret(t)
		return TokenSource{Token: t, From: "OTOMO_TOKEN"}, nil
	}
	for _, name := range []string{envServiceSecretVar(env.Name), "OTOMO_SERVICE_SECRET"} {
		if s := strings.TrimSpace(os.Getenv(name)); s != "" {
			if !strings.HasPrefix(s, ServiceSecretPrefix) {
				return TokenSource{}, Fail("auth_required", "%s is not a service account secret (it should start with %s)", name, ServiceSecretPrefix)
			}
			RegisterSecret(s)
			return TokenSource{ServiceSecret: s, From: name}, nil
		}
	}
	f, err := LoadCreds()
	if err != nil {
		return TokenSource{}, Fail("auth_required", "cannot read stored credentials: %v", err)
	}
	if c, ok := f.Environments[env.Name]; ok {
		if strings.TrimRight(c.BaseURL, "/") != strings.TrimRight(env.BaseURL, "/") {
			return TokenSource{}, Fail("auth_required", "the stored login for %s was made against %s, not %s", env.Name, c.BaseURL, env.BaseURL).
				WithHint("Run `otomo login --env " + env.Name + "` again.")
		}
		return TokenSource{Token: c.AccessToken, From: "login", Stored: &c}, nil
	}
	return TokenSource{}, Fail("auth_required", "no credentials for environment %s", env.Name)
}
