// Package servicekey admits the telemetry service's one internal caller: Session's privacy
// orchestrator, presenting telemetry_session.key (design/41-player-data-rights.md) as
// Authorization: Bearer <key>. The key file holds base64url text of at least 32 random bytes, the
// same scheme as every other otomo service key (design/13 decision D4).
package servicekey

import (
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
)

// minKeyBytes is the shortest decoded key accepted: a generated key is 32 random bytes.
const minKeyBytes = 32

// Key is one accepted key, and during a rotation the key it replaces. The zero value admits
// nobody.
type Key struct {
	raw []byte
	// previous is the key a rotation is retiring (PreviousSuffix), when its file is present.
	previous []byte
}

// PreviousSuffix is appended to the key file's path to name the key a rotation is retiring.
// While that file exists, both are admitted, so Session can be restarted onto the new key
// without a refused call (docs/guide/key-rotation.md).
const PreviousSuffix = ".previous"

func decode(text string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(text), "="))
}

// Load reads a key file, and path+PreviousSuffix when it exists. Key material never appears
// in an error.
func Load(path string) (Key, error) {
	key, err := readKey(path)
	if err != nil {
		return Key{}, err
	}
	prev, err := readKey(path + PreviousSuffix)
	if errors.Is(err, fs.ErrNotExist) {
		return Key{raw: key}, nil
	}
	if err != nil {
		return Key{}, err
	}
	return Key{raw: key, previous: prev}, nil
}

func readKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the service key file %q: %w", path, err)
	}
	key, err := decode(string(raw))
	if err != nil || len(key) < minKeyBytes {
		return nil, fmt.Errorf("the service key file %q does not hold a key (want %d base64url-encoded random bytes)", path, minKeyBytes)
	}
	return key, nil
}

// Admits reports whether an Authorization header presents this key, in constant time.
func (k Key) Admits(header string) bool {
	if len(k.raw) == 0 {
		return false
	}
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	presented, err := decode(token)
	// Both comparisons run whenever a previous key is loaded, so the time taken does not say
	// which matched.
	same := subtle.ConstantTimeCompare(presented, k.raw)
	if k.previous != nil {
		same |= subtle.ConstantTimeCompare(presented, k.previous)
	}
	return err == nil && same == 1
}

// Require admits a request only when it presents the key; anything else is answered by deny.
func (k Key) Require(deny http.HandlerFunc, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !k.Admits(r.Header.Get("Authorization")) {
			deny(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
