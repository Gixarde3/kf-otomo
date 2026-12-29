// The JWKS export file: the trust root every verifier reads (01-auth §5.2).

package token

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// exportPerms is the export file's mode. The document is public key material, so
// every verifier may read it; only Auth's mount of the directory is writable.
const exportPerms = fs.FileMode(0o644)

// WriteJWKSFile writes raw to path atomically: a temporary file in the same directory,
// then a rename over the old one. A verifier that stats or reads the path mid-write
// sees either the previous document or the new one, never a torn one, which is what
// lets it keep the last good set on a bad read without ever reading a half file.
func WriteJWKSFile(path string, raw []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("export jwks: create temporary file in %s: %w", dir, err)
	}
	name := tmp.Name()
	// Remove the temporary file on any failure; after a successful rename the
	// name no longer exists and this is a no-op.
	defer func() { _ = os.Remove(name) }()

	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("export jwks: write %s: %w", name, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("export jwks: sync %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("export jwks: close %s: %w", name, err)
	}
	// CreateTemp makes the file 0600; the verifiers run as other users.
	if err := os.Chmod(name, exportPerms); err != nil {
		return fmt.Errorf("export jwks: chmod %s: %w", name, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("export jwks: rename to %s: %w", path, err)
	}
	return nil
}
