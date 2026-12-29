// Package pepper holds the deployment's device pepper: 32 or more secret bytes, read
// from a file at startup, that every derived identifier in Auth is keyed with.
//
// One key covers several namespaces ("device:", "ip:", "ua:", "account:"), and Derive
// is the only way to use it, so a value derived in one namespace can never equal a
// value derived in another (01-auth §5.4). The bytes never leave this package: nothing
// here returns them, formats them or logs them.
//
// The pepper is write-once. An external_id cannot be recomputed from its hash, so a
// replaced or lost pepper strands every device binding written under it.
package pepper

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
)

// MinBytes is the shortest pepper Load accepts, and the length Generate writes.
const MinBytes = 32

// fileMode is the mode Generate writes the pepper with: readable by its owner only.
const fileMode = fs.FileMode(0o400)

// Namespaces for Derive. Each is a distinct prefix on the HMAC input.
const (
	NamespaceDevice  = "device"
	NamespaceIP      = "ip"
	NamespaceUA      = "ua"
	NamespaceAccount = "account"
)

// Pepper is a loaded pepper. The zero value is not usable; build one with Load or
// FromBytes.
type Pepper struct {
	key []byte
}

// FromBytes returns a Pepper over a copy of key. It is for tests and for Load; it
// applies the same length rule Load does.
func FromBytes(key []byte) (*Pepper, error) {
	if len(key) < MinBytes {
		return nil, fmt.Errorf("pepper is %d bytes, want at least %d", len(key), MinBytes)
	}
	return &Pepper{key: append([]byte(nil), key...)}, nil
}

// Load reads the pepper at path. It fails when the file is missing, shorter than
// MinBytes, or (on Unix) readable or writable by anyone but its owner. Errors name the
// path and never the contents. log receives the one debug line for a platform where
// the mode cannot be checked.
func Load(path string, log *slog.Logger) (*Pepper, error) {
	if path == "" {
		return nil, errors.New("AUTH_DEVICE_PEPPER_FILE is not set")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("AUTH_DEVICE_PEPPER_FILE %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("AUTH_DEVICE_PEPPER_FILE %s: %w", path, err)
	}
	if err := checkMode(path, info, log); err != nil {
		return nil, err
	}
	// A pepper is a short secret, not a document; the limit only bounds a mistake
	// such as pointing the variable at a log file.
	key, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return nil, fmt.Errorf("AUTH_DEVICE_PEPPER_FILE %s: %w", path, err)
	}
	p, err := FromBytes(key)
	clear(key)
	if err != nil {
		return nil, fmt.Errorf("AUTH_DEVICE_PEPPER_FILE %s: %w", path, err)
	}
	return p, nil
}

// Generate writes MinBytes random bytes to path with mode 0400. It refuses to replace
// an existing file, for the same reason the signing key is never overwritten: a new
// pepper strands every binding written under the old one.
func Generate(path string) error {
	key := make([]byte, MinBytes)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("generate pepper: %w", err)
	}
	defer clear(key)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s already exists; refusing to overwrite the pepper", path)
		}
		return fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := f.Write(key); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// Derive returns HMAC-SHA256(pepper, namespace + ":" + value). It is the only use of
// the pepper, so every derived value is domain-separated by construction.
func (p *Pepper) Derive(namespace, value string) []byte {
	mac := hmac.New(sha256.New, p.key)
	mac.Write([]byte(namespace))
	mac.Write([]byte{':'})
	mac.Write([]byte(value))
	return mac.Sum(nil)
}

// String keeps the key out of any accidental %v or slog.Any.
func (p *Pepper) String() string { return "pepper(redacted)" }

// LogValue keeps the key out of structured logs for the same reason.
func (p *Pepper) LogValue() slog.Value { return slog.StringValue("pepper(redacted)") }
