package main

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"

	"github.com/otomo-live/otomo/services/allocator/internal/config"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
)

// serviceKeyPaths names the key file of every role the Allocator accepts.
//
// Four roles are required: Session, the game server, the Gameplay Proxy and the Matchmaker.
// A missing or malformed file for any of them stops the service at start-up, because the
// first real request would otherwise be a 401 with no hint which secret to regenerate.
//
// The Dashboard and Patch roles are optional. The Dashboard only authorises the staff read of
// each server's reported release (GET /internal/servers/status), and Patch only authorises the
// host lookup behind a player's replay upload (GET /internal/matches/{id}/host). Both arrived
// after the others, so a host whose secrets were generated before they existed must still be
// able to start the Allocator. When a file is absent the role is left out and its route answers
// 401 to every caller; run deploy/scripts/generate-secrets.sh to create the key and restart to
// switch it on. A file that exists but cannot be read, or is malformed, is still a start-up
// failure: that is a broken secret, not a feature that was never set up.
func serviceKeyPaths(cfg config.Config, log *slog.Logger) map[servicekey.Role]string {
	paths := map[servicekey.Role]string{
		servicekey.RoleSession:    cfg.SessionKeyPath,
		servicekey.RoleGameServer: cfg.GameServerKeyPath,
		servicekey.RoleProxy:      cfg.ProxyKeyPath,
		servicekey.RoleMatchmaker: cfg.MatchmakerKeyPath,
	}
	optionalKey(paths, log, servicekey.RoleDashboard, cfg.DashboardKeyPath, "the staff read of game-server releases")
	optionalKey(paths, log, servicekey.RolePatch, cfg.PatchKeyPath, "Patch's host check for player replay uploads")
	return paths
}

// optionalKey adds role's key file to paths when it exists (or is unusable, so LoadKeys reports
// it), and leaves the role out with a warning when it is simply not there.
func optionalKey(paths map[servicekey.Role]string, log *slog.Logger, role servicekey.Role, path, feature string) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		paths[role] = path
	case errors.Is(err, fs.ErrNotExist):
		log.Warn("the "+string(role)+" key file was not found; "+feature+" is off. "+
			"Run deploy/scripts/generate-secrets.sh and restart to enable it",
			slog.String("path", path))
	default:
		// Let LoadKeys report the real problem (permissions, a directory, ...).
		paths[role] = path
	}
}
