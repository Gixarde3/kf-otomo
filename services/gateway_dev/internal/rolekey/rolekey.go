// Package rolekey holds the static keys this edge presents to an upstream that
// authenticates its caller by key rather than by access token.
//
// ops is the one such upstream. Its admin API admits a service key whose role
// states the caller's bar (viewer < live_ops < admin), and the operator's
// browser never holds one: the key's holder is, in ops's own words, "whatever
// sits between the console and this service" (services/ops/internal/api/
// maintenance.go). This gateway is that caller. So it keeps one key per staff
// role, loads them once at startup, and presents the key for the role the staff
// token actually proved - never a fixed higher one - which leaves the upstream's
// own role check doing exactly the work it did before.
//
// This is the transport half of decision G7 in design/25-ops-gates.md, which has
// the admin API verifying staff tokens itself. When that lands, the key set and
// this package go away and the caller's token is forwarded instead.
package rolekey

import (
	"encoding/base64"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// minKeyBytes is the shortest decoded key accepted: generate-secrets.sh writes 32
// random bytes, and anything shorter is a hand-rolled key or a truncated file.
const minKeyBytes = 32

// roleNames is the config-side spelling of the staff ladder. It is the same
// vocabulary the identity contract (§5) and ops's admin key set use, so
// `viewer=...` means the same thing on both sides of the hop.
var roleNames = map[string]router.Role{
	"viewer":   router.RoleViewer,
	"live_ops": router.RoleLiveOps,
	"admin":    router.RoleAdmin,
}

// Parse turns "viewer=<path>,live_ops=<path>,admin=<path>" into one key file per
// role. An empty value is an empty map, which the caller decides the meaning of
// (this service refuses those routes rather than opening them). Otherwise every
// entry must name a role, no role may be named twice, and all three roles must be
// present: an unknown role is a typo that would leave a caller unable to
// authenticate, and a missing role is a caller that could never reach ops.
func Parse(raw string) (map[string]string, error) {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}

	var problems []string
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		role, path, ok := strings.Cut(entry, "=")
		role, path = strings.TrimSpace(role), strings.TrimSpace(path)
		if !ok || role == "" || path == "" {
			problems = append(problems, fmt.Sprintf("%q is not role=path", entry))
			continue
		}
		if _, known := roleNames[role]; !known {
			problems = append(problems, fmt.Sprintf("%q is not a staff role (viewer, live_ops, admin)", role))
			continue
		}
		if _, dup := out[role]; dup {
			problems = append(problems, fmt.Sprintf("%s is named twice", role))
			continue
		}
		out[role] = path
	}
	for role := range roleNames {
		if _, ok := out[role]; !ok {
			problems = append(problems, fmt.Sprintf("%s has no key file", role))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("invalid key paths: %s", strings.Join(problems, "; "))
	}
	return out, nil
}

// Keys is the loaded set: one ready-to-send Authorization value per role.
// Read-only after Load and safe for concurrent use.
type Keys struct {
	byRole map[router.Role]string
}

// Load reads the key file named for each role. Every problem is reported at once
// and key material never appears in an error, so a start-up failure is safe to
// paste into a ticket.
func Load(paths map[string]string) (*Keys, error) {
	keys := &Keys{byRole: make(map[router.Role]string, len(paths))}
	roles := make([]string, 0, len(paths))
	for role := range paths {
		roles = append(roles, role)
	}
	sort.Strings(roles)

	var problems []string
	for _, role := range roles {
		file := paths[role]
		raw, err := os.ReadFile(file)
		if err != nil {
			problems = append(problems, fmt.Sprintf("read %s key file %q: %v", role, file, err))
			continue
		}
		// The file's text, minus the trailing newline `openssl ... > file` and an
		// editor both leave. That exact text is what goes on the wire, so the
		// upstream decodes the bytes this service validated.
		text := strings.TrimSpace(string(raw))
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(text, "="))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s key file %q is not base64url", role, file))
			continue
		}
		if len(decoded) < minKeyBytes {
			problems = append(problems, fmt.Sprintf("%s key file %q holds %d bytes, want at least %d",
				role, file, len(decoded), minKeyBytes))
			continue
		}
		keys.byRole[roleNames[role]] = "Bearer " + text
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("invalid role keys: %s", strings.Join(problems, "; "))
	}
	return keys, nil
}

// Bearer returns the Authorization value for a role, and whether the set holds
// one. A role of 0 is "no staff role at all", which never has a key.
func (k *Keys) Bearer(role router.Role) (string, bool) {
	if k == nil {
		return "", false
	}
	value, ok := k.byRole[role]
	return value, ok
}
