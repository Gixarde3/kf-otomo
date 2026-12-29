//go:build unix

package pepper

import (
	"fmt"
	"io/fs"
	"log/slog"
)

// checkMode refuses a pepper file that anyone but its owner can read or write. The
// container runs as the file's owner, so 0400 or 0600 is all it ever needs.
func checkMode(path string, info fs.FileInfo, _ *slog.Logger) error {
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("AUTH_DEVICE_PEPPER_FILE %s is mode %04o; it must not be group- or world-accessible (chmod 0400)", path, perm)
	}
	return nil
}
