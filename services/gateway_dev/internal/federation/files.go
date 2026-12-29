package federation

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The files the fleet service writes (services/fleet/internal/federation). Their shapes are repeated
// here rather than imported, because each service is its own module; keep the JSON names in step.

// Console directory (GATEWAY_DEV_FEDERATION_CONSOLE_DIR).
const (
	MembersFile    = "members.json"
	ClientKeyFile  = "console.key"
	ClientCertFile = "console.crt"
	CABundleFile   = "ca.crt"
)

// Member directory (GATEWAY_DEV_FEDERATION_MEMBER_DIR).
const (
	ServerKeyFile  = "server.key"
	ServerCertFile = "server.crt"
	ConsoleCAFile  = "console-ca.crt"
	ConsoleFile    = "console.json"
)

// MembersDoc is members.json.
type MembersDoc struct {
	Console     string        `json:"console"`
	GeneratedAt time.Time     `json:"generated_at"`
	Members     []MemberEntry `json:"members"`
}

// MemberEntry is one member in members.json.
type MemberEntry struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	URL     string   `json:"url"`
	Serials []string `json:"serials"`
}

// ConsoleDoc is console.json.
type ConsoleDoc struct {
	Console   string    `json:"console"`
	ClientURI string    `json:"client_uri"`
	Member    string    `json:"member"`
	NotAfter  time.Time `json:"not_after"`
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func readPool(path string) (*x509.CertPool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	n := 0
	for {
		var block *pem.Block
		block, raw = pem.Decode(raw)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		pool.AddCert(c)
		n++
	}
	if n == 0 {
		return nil, fmt.Errorf("%s holds no certificate", path)
	}
	return pool, nil
}

// keyPair is a key and certificate on disk that may be replaced while the process runs: the
// console's client certificate is re-issued every few days, a member's listener certificate at each
// enrolment. It is re-read when either file's modification time changes (looked at most every
// recheck), and a pair that does not load keeps the last good one.
type keyPair struct {
	certPath, keyPath string
	recheck           time.Duration

	mu      sync.Mutex
	cur     *tls.Certificate
	modCert time.Time
	modKey  time.Time
	checked time.Time
	lastErr error
}

func newKeyPair(dir, certName, keyName string) (*keyPair, error) {
	k := &keyPair{certPath: filepath.Join(dir, certName), keyPath: filepath.Join(dir, keyName), recheck: 5 * time.Second}
	if _, err := k.get(); err != nil {
		return nil, err
	}
	return k, nil
}

func (k *keyPair) get() (*tls.Certificate, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	if k.cur != nil && now.Sub(k.checked) < k.recheck {
		return k.cur, nil
	}
	k.checked = now
	sc, errC := os.Stat(k.certPath)
	sk, errK := os.Stat(k.keyPath)
	if errC == nil && errK == nil && k.cur != nil && sc.ModTime().Equal(k.modCert) && sk.ModTime().Equal(k.modKey) {
		return k.cur, nil
	}
	if err := errors.Join(errC, errK); err != nil {
		if k.cur != nil {
			return k.cur, nil
		}
		return nil, err
	}
	if err := checkKeyMode(k.keyPath, sk.Mode()); err != nil {
		return nil, err
	}
	pair, err := tls.LoadX509KeyPair(k.certPath, k.keyPath)
	if err != nil {
		k.lastErr = err
		if k.cur != nil {
			return k.cur, nil // mid-replacement: the new key beside the old certificate
		}
		return nil, err
	}
	if pair.Leaf == nil && len(pair.Certificate) > 0 {
		pair.Leaf, _ = x509.ParseCertificate(pair.Certificate[0])
	}
	k.cur, k.modCert, k.modKey = &pair, sc.ModTime(), sk.ModTime()
	return k.cur, nil
}

func checkKeyMode(path string, mode os.FileMode) error {
	if os.PathSeparator == '\\' {
		return nil
	}
	if mode.Perm()&0o077 != 0 {
		return fmt.Errorf("%s is readable by group or other (mode %o)", path, mode.Perm())
	}
	return nil
}
