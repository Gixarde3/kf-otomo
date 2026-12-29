package hooks

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// NewClient is the HTTP client hooks are called with: TLS 1.2 or later, no redirects (a hook's
// answer comes from the URL the release names, not from wherever that URL points next), and an
// overall ceiling above every binding's own timeout.
func NewClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	transport.MaxIdleConnsPerHost = 8
	return &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("a hook may not redirect")
		},
	}
}

// DirSecrets resolves a secret name to the contents of the file of that name in dir, trimmed of
// surrounding whitespace (a key written with a trailing newline is the same key). The name is a
// plain file name: anything that would leave dir is refused.
func DirSecrets(dir string) Secrets {
	return func(name string) ([]byte, error) {
		if dir == "" {
			return nil, fmt.Errorf("no hook secrets directory is configured (ECONOMY_HOOK_SECRETS_DIR) for secret %q", name)
		}
		if name == "" || strings.HasPrefix(name, ".") || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("secret name %q is not a plain file name", name)
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("read hook secret %q: %w", name, err)
		}
		return bytes.TrimSpace(raw), nil
	}
}
