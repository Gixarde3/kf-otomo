//go:build !unix

package pepper

import (
	"io/fs"
	"log/slog"
)

// checkMode cannot check permission bits here: Windows file ACLs do not map onto the
// Unix group and world bits, and Go reports a synthetic mode. Production runs on
// Linux, where mode_unix.go applies.
func checkMode(path string, _ fs.FileInfo, log *slog.Logger) error {
	if log != nil {
		log.Debug("pepper file mode check skipped on this platform", slog.String("path", path))
	}
	return nil
}
